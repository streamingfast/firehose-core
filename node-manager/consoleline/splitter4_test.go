package consoleline

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math/rand"
	"strings"
	"testing"

	pbbstream "github.com/streamingfast/bstream/pb/sf/bstream/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func testEnvelope(t *testing.T, num uint64, payload []byte) []byte {
	t.Helper()

	envelope, err := proto.Marshal(&pbbstream.Block{
		Number:    num,
		Id:        fmt.Sprintf("h%d", num),
		ParentId:  fmt.Sprintf("h%d", num-1),
		ParentNum: num - 1,
		Timestamp: timestamppb.New(timestamppb.Now().AsTime()),
		LibNum:    num - 5,
		Payload:   &anypb.Any{TypeUrl: "type.googleapis.com/sf.test.Block", Value: payload},
		Timings:   &pbbstream.BlockTimings{StartedAt: timestamppb.Now()},
	})
	require.NoError(t, err)
	return envelope
}

func textBlock4(envelope []byte) string {
	return fmt.Sprintf("FIRE BLOCK %d %s\n", len(envelope), base64.StdEncoding.EncodeToString(envelope))
}

func binaryFrame(envelope []byte, withCRC bool) []byte {
	var out bytes.Buffer
	out.Write(binary.BigEndian.AppendUint32(nil, MagicBinaryFrame))
	out.WriteByte(0)
	out.Write(binary.BigEndian.AppendUint32(nil, uint32(len(envelope))))
	out.Write(binary.BigEndian.AppendUint32(nil, uint32(len(envelope))))
	out.Write(envelope)
	if withCRC {
		out.Write(binary.BigEndian.AppendUint32(nil, crc32.Checksum(envelope, crc32.MakeTable(crc32.Castagnoli))))
	}
	return out.Bytes()
}

func runSplitter(input []byte, chunk int, decode bool) (out []collected, err error) {
	splitter := NewSplitter(0, func(line string) { out = append(out, collected{Text: line}) }, func() func(*Block) {
		if !decode {
			return nil
		}
		return func(b *Block) { out = append(out, collected{Block: b}) }
	}())

	for data := input; len(data) > 0; {
		part := data[:min(len(data), chunk)]
		data = data[len(part):]
		if _, err = splitter.Write(part); err != nil {
			return out, err
		}
	}

	return out, splitter.Close()
}

var chunkSizes = map[string]int{"1 byte": 1, "32 KiB": 32 * 1024, "whole": 1 << 30}

func TestSplitter4_TextRoundTrip(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	payloads := [][]byte{randomPayload(r, 1), randomPayload(r, 2), randomPayload(r, 3), randomPayload(r, 100), randomPayload(r, 70001), nil}

	for _, features := range []string{`{}`, `{"info":{"node":{"name":"geth"}}}`} {
		input := "FIRE INIT 4.0 " + features + "\nlog before\n"
		var envelopes [][]byte
		for i, payload := range payloads {
			envelope := testEnvelope(t, uint64(10+i), payload)
			envelopes = append(envelopes, envelope)
			input += textBlock4(envelope) + "log between\n"
		}

		for name, chunk := range chunkSizes {
			t.Run(fmt.Sprintf("%s/%s", features, name), func(t *testing.T) {
				got, err := runSplitter([]byte(input), chunk, true)
				require.NoError(t, err)

				var blocks []*Block
				var texts []string
				for _, c := range got {
					if c.Block != nil {
						blocks = append(blocks, c.Block)
					} else {
						texts = append(texts, c.Text)
					}
				}

				require.Len(t, blocks, len(envelopes))
				for i, block := range blocks {
					require.NoError(t, block.Err)
					assert.Equal(t, len(envelopes[i]), len(block.Payload))
					assert.Equal(t, len(envelopes[i]), cap(block.Payload), "buffer must be exactly sized")
					assert.True(t, bytes.Equal(envelopes[i], block.Payload))
					assert.Equal(t, fmt.Sprint(len(envelopes[i])), block.Header)
				}
				assert.Equal(t, 2+len(envelopes), len(texts))
			})
		}
	}
}

func TestSplitter4_TextErrors(t *testing.T) {
	envelope := testEnvelope(t, 10, []byte("hello world"))
	encoded := base64.StdEncoding.EncodeToString(envelope)
	size := len(envelope)

	tests := map[string]struct {
		line      string
		expectErr string
	}{
		"length too small":    {fmt.Sprintf("FIRE BLOCK %d %s", size-1, encoded), "larger than envelope_len"},
		"length too large":    {fmt.Sprintf("FIRE BLOCK %d %s", size+1, encoded), "envelope_len says"},
		"length not a number": {fmt.Sprintf("FIRE BLOCK x %s", encoded), "invalid envelope_len"},
		"length negative":     {fmt.Sprintf("FIRE BLOCK -1 %s", encoded), "invalid envelope_len"},
		"length huge":         {fmt.Sprintf("FIRE BLOCK 99999999999 %s", encoded), "above the maximum"},
		"bad base64":          {fmt.Sprintf("FIRE BLOCK %d %s$", size, encoded[:len(encoded)-1]), "illegal base64"},
		"data after padding":  {fmt.Sprintf("FIRE BLOCK 1 YQ==%s", encoded), ""},
	}

	for name, test := range tests {
		for chunkName, chunk := range chunkSizes {
			t.Run(name+"/"+chunkName, func(t *testing.T) {
				got, err := runSplitter([]byte("FIRE INIT 4.0 {}\n"+test.line+"\n"+textBlock4(envelope)), chunk, true)
				require.NoError(t, err)

				require.Len(t, got, 3)
				require.NotNil(t, got[1].Block)
				require.Error(t, got[1].Block.Err)
				assert.Contains(t, got[1].Block.Err.Error(), test.expectErr)
				require.NotNil(t, got[2].Block, "the next block is still read")
				require.NoError(t, got[2].Block.Err)
			})
		}
	}
}

func TestSplitter4_UnsupportedInitStaysText(t *testing.T) {
	envelope := testEnvelope(t, 10, []byte("x"))

	for _, init := range []string{`{"features":{"compression":"ZSTD"}}`, `{"features":{"future":1}}`, `{"features":{"fd":{"number":3}}}`} {
		got, err := runSplitter([]byte("FIRE INIT 4.0 "+init+"\n"+textBlock4(envelope)), 1<<30, true)
		require.NoError(t, err)
		require.Len(t, got, 2)
		assert.Nil(t, got[1].Block, init)
	}
}

func TestSplitter4_BinaryRoundTrip(t *testing.T) {
	r := rand.New(rand.NewSource(2))

	for _, withCRC := range []bool{true, false} {
		features := `{"features":{"encoding":"BINARY"}}`
		if !withCRC {
			features = `{"features":{"encoding":"BINARY","checksum":"NONE_CHECKSUM"}}`
		}

		var envelopes [][]byte
		input := []byte("FIRE INIT 4.0 " + features + "\nlog 1\n")
		for i, size := range []int{1, 100, 70000, 0} {
			envelope := testEnvelope(t, uint64(10+i), randomPayload(r, size))
			envelopes = append(envelopes, envelope)
			input = append(input, binaryFrame(envelope, withCRC)...)
			input = append(input, []byte("log between\nF\nFB\nFBLX not a frame\n")...)
		}

		for name, chunk := range chunkSizes {
			t.Run(fmt.Sprintf("crc=%t/%s", withCRC, name), func(t *testing.T) {
				got, err := runSplitter(input, chunk, true)
				require.NoError(t, err)

				var blocks []*Block
				var texts []string
				for _, c := range got {
					if c.Block != nil {
						blocks = append(blocks, c.Block)
					} else {
						texts = append(texts, c.Text)
					}
				}

				require.Len(t, blocks, len(envelopes))
				for i, block := range blocks {
					assert.True(t, bytes.Equal(envelopes[i], block.Payload))
					assert.Equal(t, len(envelopes[i]), cap(block.Payload))
				}
				assert.Equal(t, 2+4*4, len(texts)) // init, log 1, then 4 lines for each block
				assert.Equal(t, "FBLX not a frame", texts[len(texts)-1])
			})
		}
	}
}

func TestSplitter4_BinaryCorruption(t *testing.T) {
	envelope := testEnvelope(t, 10, []byte("hello binary world"))
	init := "FIRE INIT 4.0 {\"features\":{\"encoding\":\"BINARY\"}}\n"

	mutate := func(f func(frame []byte) []byte) []byte {
		return append([]byte(init), f(binaryFrame(envelope, true))...)
	}

	tests := map[string]struct {
		input     []byte
		expectErr string
	}{
		"bad crc":           {mutate(func(f []byte) []byte { f[len(f)-1] ^= 0xff; return f }), "crc32c mismatch"},
		"corrupted payload": {mutate(func(f []byte) []byte { f[20] ^= 0x01; return f }), "crc32c mismatch"},
		"reserved flags":    {mutate(func(f []byte) []byte { f[4] = 0x02; return f }), "reserved flags"},
		"compressed flag":   {mutate(func(f []byte) []byte { f[4] = 0x01; return f }), "compression is not supported"},
		"length mismatch":   {mutate(func(f []byte) []byte { f[12]++; return f }), "differs from envelope_len"},
		"length too large":  {mutate(func(f []byte) []byte { copy(f[5:13], []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}); return f }), "above the maximum"},
		"truncated":         {mutate(func(f []byte) []byte { return f[:len(f)-6] }), "truncated"},
		"truncated header":  {mutate(func(f []byte) []byte { return f[:8] }), "truncated"},
		"interleaved log":   {mutate(func(f []byte) []byte { return append(f[:15:15], append([]byte("a log line\n"), f[15:]...)...) }), "crc32c mismatch"},
	}

	for name, test := range tests {
		for chunkName, chunk := range chunkSizes {
			t.Run(name+"/"+chunkName, func(t *testing.T) {
				_, err := runSplitter(test.input, chunk, true)
				require.ErrorContains(t, err, test.expectErr)
			})
		}
	}
}

func TestSplitter4_BinaryNeedsBlockReader(t *testing.T) {
	_, err := runSplitter([]byte("FIRE INIT 4.0 {\"features\":{\"encoding\":\"BINARY\"}}\n"), 1<<30, false)
	require.ErrorContains(t, err, "BINARY encoding requires")

	// Text 4.0 is fine with a reader that gets lines
	got, err := runSplitter([]byte("FIRE INIT 4.0 {}\nFIRE BLOCK 1 AA==\n"), 1<<30, false)
	require.NoError(t, err)
	assert.Len(t, got, 2)
}

func TestSplitter4_MaxLineLength(t *testing.T) {
	envelope := testEnvelope(t, 10, []byte("hello"))
	line := strings.TrimSuffix(textBlock4(envelope), "\n")

	splitter := newSplitter(len(line)-1, 0, func(string) {}, func(*Block) {})
	_, err := splitter.Write([]byte("FIRE INIT 4.0 {}\n"))
	require.NoError(t, err)
	_, err = splitter.Write([]byte(line + "\n"))
	require.ErrorIs(t, err, ErrLineTooLong)
}

// Regression: 1.0 / 3.0 / 3.1 keep reading with their own header after a 4.0 stream
func TestSplitter4_VersionSwitch(t *testing.T) {
	input := "FIRE INIT 4.0 {}\nFIRE INIT 3.0 sf.test.Block\n" + blockLine(1, []byte("abc")) + "\n"
	got, err := runSplitter([]byte(input), 1<<30, true)
	require.NoError(t, err)
	require.Len(t, got, 3)
	require.NotNil(t, got[2].Block)
	assert.Equal(t, "abc", string(got[2].Block.Payload))
}
