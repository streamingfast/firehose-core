package firecore

import (
	"encoding/base64"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/streamingfast/bstream"
	pbbstream "github.com/streamingfast/bstream/pb/sf/bstream/v1"
	"github.com/streamingfast/dstore"
	"github.com/streamingfast/firehose-core/internal/utils"
	"github.com/streamingfast/firehose-core/node-manager/consoleline"
	nmmetrics "github.com/streamingfast/firehose-core/node-manager/metrics"
	"github.com/streamingfast/firehose-core/node-manager/mindreader"
	"github.com/stretchr/testify/require"
)

// e2ePayload returns the real block bytes when BENCH_BLOCK_PB points to a serialized chain
// block (size is then ignored), otherwise random bytes of the given size.
func e2ePayload(size int) []byte {
	if f := os.Getenv("BENCH_BLOCK_PB"); f != "" {
		if data, err := os.ReadFile(f); err == nil {
			return data
		}
	}
	p := make([]byte, size)
	rand.New(rand.NewSource(1)).Read(p)
	return p
}

// TestE2EReaderLatency measures wall latency of one block through the reader in-process,
// idle between blocks (no queueing): tracer write(2) into an OS pipe -> io.Copy into
// the splitter -> consoleLines channel -> ReadBlock -> ClampLibNum -> blocks channel ->
// Archiver.StoreBlock (local dir) -> "push" (timestamp). Same goroutine layout as
// MindReaderPlugin. Reports p50/p99/max per payload size and a per-stage split.
//
//	BENCH_E2E=1 go test . -run TestE2EReaderLatency -v
//	BENCH_E2E=1 BENCH_BLOCK_PB=/tmp/base_head.pb go test . -run TestE2EReaderLatency -v
func loadDBinZst(t *testing.T, path string, limit int) [][]byte {
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	zr, err := zstd.NewReader(f)
	require.NoError(t, err)
	defer zr.Close()
	reader, err := bstream.NewDBinBlockReader(zr)
	require.NoError(t, err)
	var out [][]byte
	for len(out) < limit {
		blk, err := reader.Read()
		if err != nil {
			break
		}
		out = append(out, blk.Payload.Value)
	}
	return out
}

func TestE2EReaderLatency(t *testing.T) {
	if os.Getenv("BENCH_E2E") == "" {
		t.Skip("set BENCH_E2E=1")
	}

	sizes := []int{350 * 1024, 2 << 20, 8 << 20, 32 << 20, 100 << 20}
	if os.Getenv("BENCH_BLOCK_PB") != "" {
		sizes = []int{0}
	}

	var scenarios [][][]byte
	if f := os.Getenv("BENCH_DBIN_ZST"); f != "" {
		scenarios = append(scenarios, loadDBinZst(t, f, 400))
	} else {
		for _, size := range sizes {
			payload := e2ePayload(size)
			scenarios = append(scenarios, slices.Repeat([][]byte{payload}, 60))
		}
	}

	for _, payloads := range scenarios {
		count := len(payloads)
		total := 0
		for _, p := range payloads {
			total += len(p)
		}
		payload := make([]byte, total/count) // only used for the size label

		dir := t.TempDir()
		local, err := dstore.NewStore(filepath.Join(dir, "local"), "dbin", "", false)
		require.NoError(t, err)
		archiver := mindreader.NewArchiver(0, "default", local, local, zlogTest, tracerTest)

		consoleLines := make(chan consoleline.Line, 10000)
		blocks := make(chan *pbbstream.Block, 100)
		reader := newConsoleReader(nil, zlogTest, tracerTest)
		reader.ReadLines(consoleLines)
		require.NoError(t, reader.readInit("3.0 sf.ethereum.type.v2.Block geth 1.0"))

		type stamp struct{ sent, sentDone, split, read, stored time.Time }
		stamps := make([]stamp, count)
		done := make(chan struct{})

		// stage C: consumeReadFlow
		go func() {
			defer close(done)
			for blk := range blocks {
				i := int(blk.Number - 1000)
				require.NoError(t, archiver.StoreBlock(t.Context(), blk))
				stamps[i].stored = time.Now()
				os.Remove(filepath.Join(dir, "local", fmt.Sprintf("%010d", blk.Number))) // keep disk bounded, not timed
			}
		}()
		// stage B: readOneMessage
		go func() {
			defer close(blocks)
			for range count {
				blk, err := reader.ReadBlock()
				require.NoError(t, err)
				utils.ClampLibNum(blk, zlogTest, nmmetrics.InvalidLibNumClampedCount)
				stamps[int(blk.Number-1000)].read = time.Now()
				blocks <- blk
			}
		}()
		// stage A: splitter
		pr, pw, err := os.Pipe()
		require.NoError(t, err)
		setPipeSize(pw)
		splitter := consoleline.NewSplitter(0, func(string) {}, func(b *consoleline.Block) {
			num, _ := strconv.Atoi(b.Header[:8])
			stamps[num-1000].split = time.Now()
			consoleLines <- consoleline.Line{Block: b}
		})
		splitter.Write([]byte("FIRE INIT 3.0 sf.ethereum.type.v2.Block\n"))
		go func() {
			buf := make([]byte, 32*1024)
			for {
				n, err := pr.Read(buf)
				if n > 0 {
					splitter.Write(buf[:n])
				}
				if err != nil {
					return
				}
			}
		}()

		for i := range count {
			enc := base64.StdEncoding.EncodeToString(payloads[i])
			line := fmt.Sprintf("FIRE BLOCK %d 0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa %d 0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb %d 1700000000000000000 %s\n", 1000+i, 999+i, 990+i, enc)
			// header uses 8 digits for splitter parse above
			line = fmt.Sprintf("FIRE BLOCK %08d 0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa %d 0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb %d 1700000000000000000 %s\n", 1000+i, 999+i, 990+i, enc)
			stamps[i].sent = time.Now()
			_, err := pw.WriteString(line)
			require.NoError(t, err)
			stamps[i].sentDone = time.Now()
			time.Sleep(50 * time.Millisecond) // idle so each block is measured alone
		}
		<-done
		pw.Close()

		pct := func(f func(s stamp) time.Duration) (p50, p99, mx time.Duration) {
			d := make([]time.Duration, 0, count)
			for _, s := range stamps[min(5, count/10):] { // skip warmup
				d = append(d, f(s))
			}
			slices.Sort(d)
			return d[len(d)/2], d[len(d)*99/100], d[len(d)-1]
		}
		report := func(name string, f func(s stamp) time.Duration) {
			a, b, c := pct(f)
			t.Logf("payload=%7dKiB %-22s p50=%-9s p99=%-9s max=%s", len(payload)/1024, name, a.Round(10*time.Microsecond), b.Round(10*time.Microsecond), c.Round(10*time.Microsecond))
		}
		t.Logf("blocks=%d avg payload=%dKiB", count, len(payload)/1024)
		report("write -> split done", func(s stamp) time.Duration { return s.split.Sub(s.sent) })
		report("split -> ReadBlock", func(s stamp) time.Duration { return s.read.Sub(s.split) })
		report("ReadBlock -> stored", func(s stamp) time.Duration { return s.stored.Sub(s.read) })
		report("node write(2) blocked", func(s stamp) time.Duration { return s.sentDone.Sub(s.sent) })
		report("TOTAL write -> stored", func(s stamp) time.Duration { return s.stored.Sub(s.sent) })
	}
}
