package firecore

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"
	"unsafe"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	pbbstream "github.com/streamingfast/bstream/pb/sf/bstream/v1"
	"github.com/streamingfast/firehose-core/node-manager/consoleline"
	"github.com/streamingfast/firehose-core/node-manager/superviser"
	"github.com/streamingfast/shutter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func envelope4(t *testing.T, block *pbbstream.Block) []byte {
	t.Helper()

	out, err := proto.Marshal(block)
	require.NoError(t, err)
	return out
}

func testBlock4(num uint64, typeURL string, payload []byte) *pbbstream.Block {
	return &pbbstream.Block{
		Number:    num,
		Id:        fmt.Sprintf("h%d", num),
		ParentId:  fmt.Sprintf("h%d", num-1),
		ParentNum: num - 1,
		Timestamp: timestamppb.New(time.Unix(1700000000, int64(num))),
		LibNum:    num - 5,
		Payload:   &anypb.Any{TypeUrl: typeURL, Value: payload},
		Trailer:   &pbbstream.BlockTrailer{Timings: &pbbstream.BlockTimings{StartedAt: timestamppb.New(time.Unix(1700000000, 1))}},
	}
}

func TestConsoleReader_Init4(t *testing.T) {
	tests := []struct {
		name      string
		line      string
		expectErr string
	}{
		{name: "defaults", line: "4.0 {}"},
		{name: "node info", line: `4.0 {"info":{"node":{"name":"geth","version":"1.10.17-fh+hotfix (deadbeef)"}}}`},
		{name: "unknown info field", line: `4.0 {"info":{"later":{"a":1},"node":{"name":"geth","version":"1"}}}`},
		{name: "binary not supported yet", line: `4.0 {"features":{"encoding":"BINARY"}}`, expectErr: "encoding BINARY"},
		{name: "unknown features field", line: `4.0 {"features":{"later":1}}`, expectErr: "unknown field"},
		{name: "unknown enum", line: `4.0 {"features":{"encoding":"CBOR"}}`, expectErr: "CBOR"},
		{name: "unknown oneof member", line: `4.0 {"features":{"unix_socket":{"path":"x"}}}`, expectErr: "unknown field"},
		{name: "compression unsupported", line: `4.0 {"features":{"compression":"ZSTD"}}`, expectErr: "compression ZSTD"},
		{name: "fd not opened", line: `4.0 {"features":{"fd":{"number":3}}}`, expectErr: "fd 3"},
		{name: "empty", line: "4.0", expectErr: "no content"},
		{name: "not json", line: "4.0 sf.ethereum.type.v2.Block", expectErr: "not a valid JSON"},
		{name: "major unsupported", line: "5.0 {}", expectErr: "unsupported"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reader := newConsoleReader(nil, zlogTest, tracerTest)

			_, err := reader.readLine("FIRE INIT " + test.line)
			if test.expectErr != "" {
				require.ErrorContains(t, err, test.expectErr)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, "4.0", reader.readerProtocolVersion)
		})
	}
}

func TestConsoleReader_Block4Text(t *testing.T) {
	reader := newConsoleReader(nil, zlogTest, tracerTest)
	_, err := reader.readLine("FIRE INIT 4.0 {}")
	require.NoError(t, err)

	payload := []byte("some chain block")
	env := envelope4(t, testBlock4(10, "type.googleapis.com/sf.test.Block", payload))

	block, err := reader.readLine(fmt.Sprintf("FIRE BLOCK %d %s", len(env), base64.StdEncoding.EncodeToString(env)))
	require.NoError(t, err)
	assert.Equal(t, uint64(10), block.Number)
	assert.Equal(t, uint64(5), block.LibNum)
	assert.Equal(t, payload, block.Payload.Value)
	assert.NotNil(t, reader.lastEnvelope)

	_, err = reader.readLine(fmt.Sprintf("FIRE BLOCK %d %s", len(env)+1, base64.StdEncoding.EncodeToString(env)))
	require.ErrorContains(t, err, "envelope_len says")

	_, err = reader.readLine("FIRE BLOCK 12")
	require.ErrorContains(t, err, "2 fields required")
}

func TestConsoleReader_Block4Decoded(t *testing.T) {
	reader := newConsoleReader(nil, zlogTest, tracerTest)
	_, err := reader.readLine("FIRE INIT 4.0 {}")
	require.NoError(t, err)

	partial := testBlock4(11, "type.googleapis.com/sf.test.Block", []byte("partial"))
	partial.PartialIndex = 2
	partial.LastPartial = true
	partial.Trailer = nil

	t.Run("zero copy and envelope", func(t *testing.T) {
		env := envelope4(t, testBlock4(10, "type.googleapis.com/sf.test.Block", bytes.Repeat([]byte("p"), 1000)))

		lines := make(chan consoleline.Line, 1)
		lines <- consoleline.Line{Block: &consoleline.Block{Header: fmt.Sprint(len(env)), Payload: env}}
		reader.ReadLines(lines)

		block, envelope, err := reader.ReadBlockEnvelope()
		require.NoError(t, err)

		assert.Same(t, unsafe.SliceData(env), unsafe.SliceData(envelope.Bytes))
		payloadStart := unsafe.SliceData(block.Payload.Value)
		assert.True(t, uintptr(unsafe.Pointer(payloadStart)) >= uintptr(unsafe.Pointer(unsafe.SliceData(env))) &&
			uintptr(unsafe.Pointer(payloadStart)) < uintptr(unsafe.Pointer(unsafe.SliceData(env)))+uintptr(len(env)), "payload must alias the envelope")

		head, tail := envelope.Trailer.Without(envelope.Bytes)
		withoutTimings := proto.Clone(block).(*pbbstream.Block)
		withoutTimings.Trailer = nil
		expected, err := proto.MarshalOptions{Deterministic: true}.Marshal(withoutTimings)
		require.NoError(t, err)
		assert.Equal(t, expected, append(append([]byte{}, head...), tail...))
		assert.False(t, envelope.Trailer.IsZero())
	})

	t.Run("partial", func(t *testing.T) {
		block, err := reader.readDecodedBlock(&consoleline.Block{Payload: envelope4(t, partial)})
		require.NoError(t, err)
		assert.Equal(t, int32(2), block.PartialIndex)
		assert.True(t, block.LastPartial)
		assert.True(t, reader.lastEnvelope.Trailer.IsZero())
	})

	t.Run("errors", func(t *testing.T) {
		_, err := reader.readDecodedBlock(&consoleline.Block{Err: fmt.Errorf("decoded payload is larger than envelope_len 3")})
		require.ErrorContains(t, err, "envelope_len")

		_, err = reader.readDecodedBlock(&consoleline.Block{Payload: []byte{0xff, 0xff}})
		require.ErrorContains(t, err, "decoding block envelope")

		noID := testBlock4(10, "type.googleapis.com/sf.test.Block", nil)
		noID.Id = ""
		_, err = reader.readDecodedBlock(&consoleline.Block{Payload: envelope4(t, noID)})
		require.ErrorContains(t, err, "id is required")

		noType := testBlock4(10, "", nil)
		_, err = reader.readDecodedBlock(&consoleline.Block{Payload: envelope4(t, noType)})
		require.ErrorContains(t, err, "type_url is required")
	})
}

func TestConsoleReader_Block4TypeChangeLoggedOnce(t *testing.T) {
	reader := newConsoleReader(nil, zlogTest, tracerTest)
	_, err := reader.readLine("FIRE INIT 4.0 {}")
	require.NoError(t, err)

	for i, typeURL := range []string{"type.googleapis.com/a.B", "type.googleapis.com/a.B", "type.googleapis.com/a.C"} {
		_, err := reader.readDecodedBlock(&consoleline.Block{Payload: envelope4(t, testBlock4(uint64(10+i), typeURL, nil))})
		require.NoError(t, err)
		assert.Equal(t, typeURL, reader.lastTypeURL)
	}
}

// Text framing, through a spawned node process and the Splitter, whatever the node writes first
func TestConsoleReader_Blocks4FromNodeProcess(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	payloads := [][]byte{make([]byte, 100), make([]byte, 5*1024*1024+7), make([]byte, 3), make([]byte, 1)}
	for _, payload := range payloads {
		r.Read(payload)
	}

	tests := map[string]struct {
		init   string
		framer func(env []byte) []byte
	}{
		"text": {`{}`, func(env []byte) []byte {
			return fmt.Appendf(nil, "FIRE BLOCK %d %s\n", len(env), base64.StdEncoding.EncodeToString(env))
		}},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			output := []byte("FIRE INIT 4.0 " + test.init + "\nsome node log\n")
			for i, payload := range payloads {
				output = append(output, test.framer(envelope4(t, testBlock4(uint64(10+i), "type.googleapis.com/sf.test.Block", payload)))...)
				output = append(output, "log after block\n"...)
			}

			outputFile := filepath.Join(t.TempDir(), "output")
			require.NoError(t, os.WriteFile(outputFile, output, 0o644))

			plugin := &linesPlugin{
				Shutter:      shutter.New(),
				decodeBlocks: true,
				lines:        make(chan string, 100),
				consoleLines: make(chan consoleline.Line, 100),
			}
			reader := newConsoleReader(plugin.lines, zlogTest, tracerTest)
			reader.ReadLines(plugin.consoleLines)

			process := superviser.New(zlogTest, "bash", []string{"-c", "cat " + outputFile})
			process.RegisterLogPlugin(plugin)
			require.NoError(t, process.Start())

			for i, payload := range payloads {
				block, envelope, err := reader.ReadBlockEnvelope()
				require.NoError(t, err)
				assert.Equal(t, uint64(10+i), block.Number)
				assert.True(t, bytes.Equal(payload, block.Payload.Value), "block %d payload differs", i)
				assert.NotEmpty(t, envelope.Bytes)
				assert.False(t, envelope.Trailer.IsZero())
			}
			assert.Equal(t, len(payloads), plugin.blockLines)
		})
	}
}

func TestConsoleReader_Block4ReceivedAt(t *testing.T) {
	reader := newConsoleReader(nil, zlogTest, tracerTest)
	_, err := reader.readLine("FIRE INIT 4.0 {}")
	require.NoError(t, err)

	tests := []struct {
		name  string
		block *pbbstream.Block
	}{
		{name: "tracer timings", block: testBlock4(10, "type.googleapis.com/sf.test.Block", []byte("p"))},
		{name: "no trailer", block: func() *pbbstream.Block {
			b := testBlock4(11, "type.googleapis.com/sf.test.Block", []byte("p"))
			b.Trailer = nil
			return b
		}()},
		{name: "trailer without timings", block: func() *pbbstream.Block {
			b := testBlock4(12, "type.googleapis.com/sf.test.Block", []byte("p"))
			b.Trailer = &pbbstream.BlockTrailer{}
			return b
		}()},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			env := envelope4(t, test.block)
			receivedAt := time.Now()

			lines := make(chan consoleline.Line, 1)
			lines <- consoleline.Line{Block: &consoleline.Block{Header: fmt.Sprint(len(env)), Payload: env, ReceivedAt: receivedAt}}
			reader.ReadLines(lines)

			block, envelope, err := reader.ReadBlockEnvelope()
			require.NoError(t, err)

			// Set in memory, in the received block only
			require.NotNil(t, block.Trailer.GetTimings().GetReceivedAt())
			assert.True(t, block.Trailer.Timings.ReceivedAt.AsTime().Equal(receivedAt))
			assert.Equal(t, receivedAt, envelope.ReceivedAt)

			// Tracer timings are kept
			assert.Equal(t, test.block.GetTrailer().GetTimings().GetStartedAt().AsTime(), block.Trailer.Timings.GetStartedAt().AsTime())

			// The envelope bytes are untouched, they never carry received_at
			untouched := &pbbstream.Block{}
			_, err = untouched.UnmarshalCopy(envelope.Bytes)
			require.NoError(t, err)
			assert.Nil(t, untouched.GetTrailer().GetTimings().GetReceivedAt())
			assert.Equal(t, env, envelope.Bytes)
		})
	}
}

func histogramCount(t *testing.T, collector prometheus.Collector) uint64 {
	t.Helper()

	ch := make(chan prometheus.Metric, 8)
	collector.Collect(ch)
	close(ch)

	var count uint64
	for metric := range ch {
		out := &dto.Metric{}
		require.NoError(t, metric.Write(out))
		count += out.GetHistogram().GetSampleCount()
	}
	return count
}

// The per block size and parse duration metrics of the 3.x path also cover the 4.0 path
func TestConsoleReader_Block4Stats(t *testing.T) {
	reader := newConsoleReader(nil, zlogTest, tracerTest)
	_, err := reader.readLine("FIRE INIT 4.0 {}")
	require.NoError(t, err)

	sizes, partials, parses := histogramCount(t, BlockSizeBytes), histogramCount(t, PartialBlockSizeBytes), histogramCount(t, BlockParseDurationSeconds)

	full := testBlock4(10, "type.googleapis.com/sf.test.Block", bytes.Repeat([]byte("p"), 100))
	partial := testBlock4(11, "type.googleapis.com/sf.test.Block", []byte("partial"))
	partial.PartialIndex = 1

	for _, block := range []*pbbstream.Block{full, partial} {
		_, err := reader.readDecodedBlock(&consoleline.Block{Payload: envelope4(t, block)})
		require.NoError(t, err)
	}

	assert.Equal(t, sizes+1, histogramCount(t, BlockSizeBytes))
	assert.Equal(t, partials+1, histogramCount(t, PartialBlockSizeBytes))
	assert.Equal(t, parses+2, histogramCount(t, BlockParseDurationSeconds))
}
