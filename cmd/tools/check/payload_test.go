package check

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/streamingfast/bstream"
	"github.com/streamingfast/dstore"
	"github.com/streamingfast/firehose-core/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/structpb"
)

const testPayloadTypeURL = "type.googleapis.com/google.protobuf.Value"

func validTestPayload(t *testing.T, num uint64) []byte {
	t.Helper()

	data, err := proto.Marshal(structpb.NewStringValue(fmt.Sprintf("block #%d", num)))
	require.NoError(t, err)
	return data
}

func TestPayloadChecker(t *testing.T) {
	valid := validTestPayload(t, 1)

	tests := []struct {
		name    string
		typeURL string
		data    []byte
		errMsg  string
	}{
		{"valid", testPayloadTypeURL, valid, ""},
		{"empty is a valid message", testPayloadTypeURL, nil, ""},
		{"truncated", testPayloadTypeURL, valid[:len(valid)-1], "unexpected EOF"},
		// field 3 (string_value) holding bytes that are not UTF-8
		{"invalid utf-8", testPayloadTypeURL, []byte{0x1a, 0x02, 0xff, 0xfe}, "UTF-8"},
		{"no payload", "", nil, "block has no payload"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			checker := newPayloadChecker(newPayloadTypes(zap.NewNop()))
			checker.check(42, test.typeURL, test.data)

			if test.errMsg == "" {
				assert.False(t, checker.broken())
				assert.Empty(t, checker.finish("0000000000"))
				return
			}

			assert.True(t, checker.broken())
			assert.Equal(t, uint64(42), checker.firstFailure)
			require.Error(t, checker.firstErr)
			assert.Contains(t, checker.firstErr.Error(), test.errMsg)
		})
	}
}

func TestPayloadChecker_CountsFailuresKeepsFirst(t *testing.T) {
	checker := newPayloadChecker(newPayloadTypes(zap.NewNop()))

	checker.check(10, testPayloadTypeURL, validTestPayload(t, 10))
	checker.check(11, testPayloadTypeURL, []byte{0x1a, 0x05})
	checker.check(12, testPayloadTypeURL, validTestPayload(t, 12))
	checker.check(13, testPayloadTypeURL, []byte{0x1a})

	assert.Equal(t, uint64(2), checker.failures)
	assert.Equal(t, uint64(11), checker.firstFailure)

	summary := checker.finish("0000000000")
	require.Len(t, summary, 1)
	assert.Contains(t, summary[0], "❌ Merged blocks file 0000000000 holds 2 block(s) whose payload does not decode, first #11 (type.googleapis.com/google.protobuf.Value)")
}

func TestPayloadChecker_UnknownTypeIsNotChecked(t *testing.T) {
	payloads := newPayloadTypes(zap.NewNop())

	for _, file := range []string{"0000000100", "0000000200"} {
		checker := newPayloadChecker(payloads)
		checker.check(1, "type.googleapis.com/sf.unknown.Block", validTestPayload(t, 1))
		checker.check(2, "type.googleapis.com/sf.unknown.Block", validTestPayload(t, 2))

		assert.False(t, checker.broken(), "the tool lacking the schema says nothing about the data")
		assert.Empty(t, checker.finish(file))
	}

	assert.Equal(t, []string{
		"> 🔶 4 block payload(s) of type type.googleapis.com/sf.unknown.Block not checked: unknown type, neither linked in this binary nor a well-known type\n",
	}, payloads.uncheckedSummary())
}

func TestPayloadTypes_ResolvesWellKnownTypes(t *testing.T) {
	// not linked in this test binary, only known from the descriptors embedded in
	// firehose-core, which is what `firecore` relies on
	payloads := newPayloadTypes(zap.NewNop())
	_, err := payloads.lookup("type.googleapis.com/sf.ethereum.type.v2.Block")
	require.NoError(t, err)

	checker := newPayloadChecker(payloads)
	checker.check(1, "type.googleapis.com/sf.ethereum.type.v2.Block", nil)
	assert.False(t, checker.broken())
}

func TestCheckMergedBlocks_ValidatePayloads(t *testing.T) {
	storeURL := "file://" + filepath.Join(t.TempDir(), "merged-blocks")
	store, err := dstore.NewDBinStore(storeURL)
	require.NoError(t, err)

	for base := uint64(100); base < 1100; base += 100 {
		corrupted := map[uint64]bool{}
		if base == 500 {
			corrupted = map[uint64]bool{510: true, 520: true}
		}
		writeCheckMergedPayloads(t, store, fmt.Sprintf("%010d", base), blockNums(base, base+99), func(num uint64) *anypb.Any {
			data := validTestPayload(t, num)
			if corrupted[num] {
				data = data[:len(data)-1]
			}
			return &anypb.Any{TypeUrl: testPayloadTypeURL, Value: data}
		})
	}

	blockRange := types.NewClosedRange(100, 1100)

	blocksOnly := runCheckMergedBlocks(t, storeURL, 100, blockRange, MergedBlocksCheckOptions{ValidateBlocks: true})
	assert.Contains(t, blocksOnly, "🆗 All files readable, no block beyond its bundle boundaries (block payloads not decoded")
	assert.NotContains(t, blocksOnly, "does not decode")

	payloads := runCheckMergedBlocks(t, storeURL, 100, blockRange, MergedBlocksCheckOptions{ValidatePayloads: true})
	assert.Contains(t, payloads, "🆗 No hole found")
	assert.Contains(t, payloads, "❌ Merged blocks file 0000000500 holds 2 block(s) whose payload does not decode, first #510 (type.googleapis.com/google.protobuf.Value)")
	assert.Contains(t, payloads, "1 merged-blocks file(s) are unreadable, hold blocks beyond their own bundle boundaries or hold block payloads that do not decode: [0000000500]")
	assert.NotContains(t, payloads, "all block payloads decode")

	for _, parallel := range []int{2, 8} {
		out := runCheckMergedBlocks(t, storeURL, 100, blockRange, MergedBlocksCheckOptions{ValidatePayloads: true, Parallel: parallel})
		assert.Equal(t, payloads, out, "parallel %d", parallel)
	}
}

func TestCheckMergedBlocks_ValidatePayloadsOnHealthyStore(t *testing.T) {
	storeURL := "file://" + filepath.Join(t.TempDir(), "merged-blocks")
	store, err := dstore.NewDBinStore(storeURL)
	require.NoError(t, err)

	for base := uint64(100); base < 400; base += 100 {
		writeCheckMergedPayloads(t, store, fmt.Sprintf("%010d", base), blockNums(base, base+99), func(num uint64) *anypb.Any {
			return &anypb.Any{TypeUrl: testPayloadTypeURL, Value: validTestPayload(t, num)}
		})
	}

	out := runCheckMergedBlocks(t, storeURL, 100, types.NewClosedRange(100, 400), MergedBlocksCheckOptions{ValidatePayloads: true, Parallel: 4})
	assert.Contains(t, out, "Payload validation requested")
	assert.Contains(t, out, "🆗 All files readable, no block beyond its bundle boundaries, all block payloads decode")
}

func TestCheckMergedBlocks_ValidatePayloadsUnknownType(t *testing.T) {
	storeURL := "file://" + filepath.Join(t.TempDir(), "merged-blocks")
	store, err := dstore.NewDBinStore(storeURL)
	require.NoError(t, err)

	for base := uint64(100); base < 400; base += 100 {
		writeCheckMergedPayloads(t, store, fmt.Sprintf("%010d", base), blockNums(base, base+99), func(num uint64) *anypb.Any {
			return &anypb.Any{TypeUrl: "type.googleapis.com/sf.unknown.Block", Value: validTestPayload(t, num)}
		})
	}

	out := runCheckMergedBlocks(t, storeURL, 100, types.NewClosedRange(100, 400), MergedBlocksCheckOptions{ValidatePayloads: true, Parallel: 4})
	assert.NotContains(t, out, "❌")
	assert.Contains(t, out, "🆗 All files readable, no block beyond its bundle boundaries, all checked block payloads decode")
	assert.Contains(t, out, "> 🔶 300 block payload(s) of type type.googleapis.com/sf.unknown.Block not checked: unknown type")
}

func TestPayloadDecoder_RuntimeFallback(t *testing.T) {
	// what a type hyperpb cannot compile, or any type off amd64/arm64, is decoded with
	descriptor := (&structpb.Value{}).ProtoReflect().Descriptor()
	valid := validTestPayload(t, 1)

	for name, runtime := range map[string]protoreflect.MessageType{
		"generated": runtimePayloadType(descriptor),
		"dynamic":   dynamicpb.NewMessageType(descriptor),
	} {
		t.Run(name, func(t *testing.T) {
			compiled := compiledPayloadType{runtime: runtime}
			var decoder payloadDecoder

			require.NoError(t, decoder.decode(compiled, valid))
			require.Error(t, decoder.decode(compiled, valid[:len(valid)-1]))
			require.Error(t, decoder.decode(compiled, []byte{0x1a, 0x02, 0xff, 0xfe}))
		})
	}
}

// writeCheckMergedPayloads writes exactly the given blocks, in order, with the given payloads.
func writeCheckMergedPayloads(t *testing.T, store dstore.Store, name string, nums []uint64, payload func(num uint64) *anypb.Any) {
	t.Helper()

	var buf bytes.Buffer
	writer, err := bstream.NewDBinBlockWriter(&buf)
	require.NoError(t, err)

	for _, num := range nums {
		block := newCheckTestBlock(num)
		block.Payload = payload(num)
		require.NoError(t, writer.Write(block))
	}

	require.NoError(t, store.WriteObject(context.Background(), name, bytes.NewReader(buf.Bytes())))
}
