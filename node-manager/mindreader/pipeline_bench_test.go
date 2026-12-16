package mindreader

import (
	"context"
	"encoding/binary"
	"fmt"
	"google.golang.org/protobuf/proto"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	pbbstream "github.com/streamingfast/bstream/pb/sf/bstream/v1"
	"github.com/streamingfast/dstore"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func benchBlock(num uint64, size int) *pbbstream.Block {
	payload := make([]byte, size)
	rand.New(rand.NewSource(int64(num))).Read(payload)
	return &pbbstream.Block{
		Id: fmt.Sprintf("%064x", num), Number: num, ParentId: fmt.Sprintf("%064x", num-1), ParentNum: num - 1,
		Timestamp: timestamppb.Now(), LibNum: num - 10,
		Payload: &anypb.Any{TypeUrl: "type.googleapis.com/sf.ethereum.type.v2.Block", Value: payload},
	}
}

// BenchmarkStoreBlock: Archiver.StoreBlock into a local (uncompressed "dbin") store on the
// benchmark temp dir, exactly like MindReaderPlugin does.
func BenchmarkStoreBlock(b *testing.B) {
	for _, size := range []int{2300 * 1024, 16 << 20, 100 << 20} {
		b.Run(fmt.Sprintf("payload=%dKiB", size/1024), func(b *testing.B) {
			dir := b.TempDir()
			local, err := dstore.NewStore(filepath.Join(dir, "local"), "dbin", "", false)
			require.NoError(b, err)
			a := NewArchiver(0, "default", local, local, testLogger, testTracer)

			block := benchBlock(1000, size)
			b.SetBytes(int64(size))
			var n uint64
			for b.Loop() {
				block.Number = 1000 + n
				n++
				require.NoError(b, a.StoreBlock(context.Background(), block))
				if n%20 == 0 { // keep disk bounded
					entries, _ := os.ReadDir(filepath.Join(dir, "local"))
					for _, e := range entries {
						os.Remove(filepath.Join(dir, "local", e.Name()))
					}
				}
			}
		})
	}
}

// slowStore wraps a store, delaying PushLocalFile for the file named slowName.
type slowStore struct {
	dstore.Store
	slowName string
	slowFor  time.Duration
	fastFor  time.Duration
	pushed   atomic.Int64
	doneAt   sync_map
}

type sync_map struct {
	m atomic.Pointer[map[string]time.Time]
}

func (s *slowStore) PushLocalFile(ctx context.Context, local, base string) error {
	d := s.fastFor
	if base == s.slowName {
		d = s.slowFor
	}
	select {
	case <-time.After(d):
	case <-ctx.Done():
		return ctx.Err()
	}
	s.pushed.Add(1)
	return os.Remove(local)
}

// TestUploadPassSlowObject shows the per-pass barrier: one slow file in a pass delays the
// next pass, so newer files wait even though they are individually fast.
// Run with: go test ./node-manager/mindreader -run TestUploadPassSlowObject -v
func TestUploadPassSlowObject(t *testing.T) {
	dir := t.TempDir()
	local, err := dstore.NewStore(dir, "dbin", "", false)
	require.NoError(t, err)

	slow := &slowStore{Store: local, slowName: "0000000001", slowFor: 5 * time.Second, fastFor: 20 * time.Millisecond}
	fu := NewFileUploader(local, slow, testLogger)

	write := func(name string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name+".dbin"), []byte("x"), 0644))
	}

	write("0000000001") // slow file, in the first pass
	ctx := t.Context()
	go fu.Start(ctx)
	defer func() { fu.Shutdown(nil); <-fu.Done() }()

	time.Sleep(700 * time.Millisecond) // pass 1 started and is blocked on the slow file
	fresh := time.Now()
	write("0000000002")

	for slow.pushed.Load() < 1 || func() bool { _, err := os.Stat(filepath.Join(dir, "0000000002.dbin")); return err == nil }() {
		time.Sleep(50 * time.Millisecond)
	}
	t.Logf("fast file written %s ago finally uploaded; its own upload takes %s; slow file takes %s", time.Since(fresh).Round(time.Millisecond), slow.fastFor, slow.slowFor)
}

// BenchmarkPushLocalFileZstd: the uploader's per-file cost when the destination is a zstd
// store (local dir standing in for the bucket, so network time is excluded). Payload is
// half random / half zeros, roughly 2:1 compressible like real EVM traces.
func BenchmarkPushLocalFileZstd(b *testing.B) {
	for _, size := range []int{2300 * 1024, 16 << 20} {
		b.Run(fmt.Sprintf("payload=%dKiB", size/1024), func(b *testing.B) {
			dir := b.TempDir()
			local, err := dstore.NewStore(filepath.Join(dir, "local"), "dbin", "", false)
			require.NoError(b, err)
			remote, err := dstore.NewStore(filepath.Join(dir, "remote"), "dbin.zst", "zstd", false)
			require.NoError(b, err)
			a := NewArchiver(0, "default", local, remote, testLogger, testTracer)
			block := benchBlock(1000, size)
			clear(block.Payload.Value[size/2:])

			b.SetBytes(int64(size))
			var n uint64
			for b.Loop() {
				b.StopTimer()
				block.Number = 1000 + n
				n++
				require.NoError(b, a.StoreBlock(context.Background(), block))
				name := ""
				_ = local.Walk(context.Background(), "", func(f string) error { name = f; return nil })
				b.StartTimer()
				require.NoError(b, remote.PushLocalFile(context.Background(), local.ObjectPath(name), name))
			}
		})
	}
}

// BenchmarkStoreBlockVariants compares the current StoreBlock path with a direct one:
// marshal into a reused buffer (dbin header + length + message laid out in place) and one
// write(2) into a temp file that is renamed, no io.Pipe, no extra goroutine, no per-call alloc.
func BenchmarkStoreBlockVariants(b *testing.B) {
	for _, size := range []int{350 * 1024, 8 << 20, 100 << 20} {
		block := benchBlock(1000, size)

		b.Run(fmt.Sprintf("current/payload=%dKiB", size/1024), func(b *testing.B) {
			dir := b.TempDir()
			local, err := dstore.NewStore(filepath.Join(dir, "local"), "dbin", "", false)
			require.NoError(b, err)
			a := NewArchiver(0, "default", local, local, testLogger, testTracer)
			b.SetBytes(int64(size))
			var n uint64
			for b.Loop() {
				block.Number = 1000 + n
				n++
				require.NoError(b, a.StoreBlock(context.Background(), block))
				os.Remove(local.ObjectPath(bstreamName(block)))
			}
		})

		b.Run(fmt.Sprintf("direct/payload=%dKiB", size/1024), func(b *testing.B) {
			dir := b.TempDir()
			var buf []byte
			b.SetBytes(int64(size))
			var n uint64
			for b.Loop() {
				block.Number = 1000 + n
				n++
				header := append([]byte{'d', 'b', 'i', 'n', 1, 0, byte(len(block.Payload.TypeUrl))}, block.Payload.TypeUrl...)
				sz := proto.Size(block)
				buf = slices.Grow(buf[:0], len(header)+4+sz)
				buf = append(buf, header...)
				buf = binary.BigEndian.AppendUint32(buf, uint32(sz))
				buf, err := proto.MarshalOptions{}.MarshalAppend(buf, block)
				require.NoError(b, err)

				tmp := filepath.Join(dir, "x.tmp")
				require.NoError(b, os.WriteFile(tmp, buf, 0644))
				final := filepath.Join(dir, bstreamName(block))
				require.NoError(b, os.Rename(tmp, final))
				os.Remove(final)
			}
		})
	}
}

func bstreamName(block *pbbstream.Block) string { return fmt.Sprintf("%010d.dbin", block.Number) }
