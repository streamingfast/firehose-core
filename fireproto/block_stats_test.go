package fireproto_test

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"

	emmansun "github.com/emmansun/base64"
	"github.com/streamingfast/firehose-core/fireproto"
	firecoreproto "github.com/streamingfast/firehose-core/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

func wellKnownBlock(t testing.TB, name protoreflect.FullName) protoreflect.MessageDescriptor {
	t.Helper()
	registry, err := firecoreproto.NewRegistry(nil)
	require.NoError(t, err)
	desc, err := registry.Files.FindDescriptorByName(name)
	require.NoError(t, err)
	return desc.(protoreflect.MessageDescriptor)
}

// Every built-in table entry must compile against the embedded descriptors, a broken path must
// fail here and not on a reader node.
func TestCompileBlockStatsPlan_BuiltinTable(t *testing.T) {
	tests := []struct {
		block     protoreflect.FullName
		elements  []string
		quantites []string
	}{
		{"sf.ethereum.type.v2.Block", []string{"transaction", "call", "log"}, []string{"gas"}},
		{"sf.solana.type.v1.Block", []string{"transaction", "instruction", "inner_instruction", "log"}, []string{"compute_unit", "fee"}},
	}
	for _, tt := range tests {
		t.Run(string(tt.block), func(t *testing.T) {
			plan, err := fireproto.CompileBlockStatsPlan(wellKnownBlock(t, tt.block))
			require.NoError(t, err)
			assert.False(t, plan.Empty())
			assert.Equal(t, tt.elements, plan.ElementKinds())
			assert.Equal(t, tt.quantites, plan.QuantityKinds())
		})
	}
}

func TestCompileBlockStatsPlan_UnknownBlockIsEmpty(t *testing.T) {
	plan, err := fireproto.CompileBlockStatsPlan(wellKnownBlock(t, "sf.near.type.v1.Block"))
	require.NoError(t, err)
	assert.True(t, plan.Empty())
}

func TestBlockStatsPlanBuilder_Errors(t *testing.T) {
	md := wellKnownBlock(t, "sf.ethereum.type.v2.Block")
	tests := map[string]func(b *fireproto.BlockStatsPlanBuilder) error{
		"unknown field":   func(b *fireproto.BlockStatsPlanBuilder) error { return b.AddElement("x", "nope") },
		"not repeated":    func(b *fireproto.BlockStatsPlanBuilder) error { return b.AddElement("x", "header") },
		"descend scalar":  func(b *fireproto.BlockStatsPlanBuilder) error { return b.AddElement("x", "number.foo") },
		"signed quantity": func(b *fireproto.BlockStatsPlanBuilder) error { return b.AddQuantity("x", "ver") },
		"non numeric":     func(b *fireproto.BlockStatsPlanBuilder) error { return b.AddQuantity("x", "hash") },
		"kind bound twice": func(b *fireproto.BlockStatsPlanBuilder) error {
			if err := b.AddElement("a", "transaction_traces"); err != nil {
				return err
			}
			return b.AddElement("b", "transaction_traces")
		},
	}
	for name, fn := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Error(t, fn(fireproto.NewBlockStatsPlanBuilder(md)))
		})
	}
}

func set(m *dynamicpb.Message, name protoreflect.Name, v protoreflect.Value) {
	m.Set(m.Descriptor().Fields().ByName(name), v)
}

func add(m *dynamicpb.Message, name protoreflect.Name) *dynamicpb.Message {
	fd := m.Descriptor().Fields().ByName(name)
	child := dynamicpb.NewMessage(fd.Message())
	if fd.IsList() {
		m.Mutable(fd).List().Append(protoreflect.ValueOfMessage(child))
	} else {
		m.Set(fd, protoreflect.ValueOfMessage(child))
	}
	return child
}

// ethBlock has `txs` transactions each with `calls` calls and `logs` receipt logs.
func ethBlock(t testing.TB, txs, calls, logs int, gas uint64) []byte {
	md := wellKnownBlock(t, "sf.ethereum.type.v2.Block")
	block := dynamicpb.NewMessage(md)
	set(block, "number", protoreflect.ValueOfUint64(42))
	set(add(block, "header"), "gas_used", protoreflect.ValueOfUint64(gas))
	for range txs {
		trx := add(block, "transaction_traces")
		set(trx, "hash", protoreflect.ValueOfBytes(make([]byte, 32)))
		set(trx, "input", protoreflect.ValueOfBytes(make([]byte, 200)))
		for range calls {
			call := add(trx, "calls")
			set(call, "input", protoreflect.ValueOfBytes(make([]byte, 100)))
			add(call, "logs")
		}
		receipt := add(trx, "receipt")
		for range logs {
			set(add(receipt, "logs"), "data", protoreflect.ValueOfBytes(make([]byte, 64)))
		}
	}
	bytes, err := proto.Marshal(block)
	require.NoError(t, err)
	return bytes
}

func TestBlockStatsPlan_ScanEthereum(t *testing.T) {
	plan, err := fireproto.CompileBlockStatsPlan(wellKnownBlock(t, "sf.ethereum.type.v2.Block"))
	require.NoError(t, err)

	stats := plan.NewStats()
	require.NoError(t, plan.Scan(ethBlock(t, 7, 3, 2, 21_000_000), stats))
	assert.Equal(t, []uint64{7, 21, 14}, stats.Elements)
	assert.Equal(t, []uint64{21_000_000}, stats.Quantities)

	// Reused stats are reset
	require.NoError(t, plan.Scan(ethBlock(t, 1, 0, 0, 5), stats))
	assert.Equal(t, []uint64{1, 0, 0}, stats.Elements)
	assert.Equal(t, []uint64{5}, stats.Quantities)

	require.NoError(t, plan.Scan(nil, stats))
	assert.Equal(t, []uint64{0, 0, 0}, stats.Elements)
}

func TestBlockStatsPlan_ScanSolana(t *testing.T) {
	md := wellKnownBlock(t, "sf.solana.type.v1.Block")
	plan, err := fireproto.CompileBlockStatsPlan(md)
	require.NoError(t, err)

	block := dynamicpb.NewMessage(md)
	for i := range 3 {
		trx := add(block, "transactions")
		message := add(add(trx, "transaction"), "message")
		for range 2 {
			add(message, "instructions")
		}
		meta := add(trx, "meta")
		set(meta, "fee", protoreflect.ValueOfUint64(5000))
		set(meta, "compute_units_consumed", protoreflect.ValueOfUint64(uint64(100*(i+1))))
		for range 2 {
			add(add(meta, "inner_instructions"), "instructions")
		}
		logs := meta.Mutable(meta.Descriptor().Fields().ByName("log_messages")).List()
		for range 4 {
			logs.Append(protoreflect.ValueOfString("Program log: hello"))
		}
	}
	payload, err := proto.Marshal(block)
	require.NoError(t, err)

	stats := plan.NewStats()
	require.NoError(t, plan.Scan(payload, stats))
	// transaction, instruction, inner_instruction, log
	assert.Equal(t, []uint64{3, 6, 6, 12}, stats.Elements)
	// compute_unit, fee
	assert.Equal(t, []uint64{600, 15000}, stats.Quantities)
}

func TestBlockStatsPlan_PackedScalars(t *testing.T) {
	// SourceCodeInfo.Location.path is a packed `repeated int32`, each value counts as one element.
	md := (&descriptorpb.FileDescriptorProto{}).ProtoReflect().Descriptor()
	builder := fireproto.NewBlockStatsPlanBuilder(md)
	require.NoError(t, builder.AddElement("location", "source_code_info.location"))
	require.NoError(t, builder.AddElement("path_value", "source_code_info.location.path"))
	plan := builder.Build()

	payload, err := proto.Marshal(&descriptorpb.FileDescriptorProto{
		SourceCodeInfo: &descriptorpb.SourceCodeInfo{Location: []*descriptorpb.SourceCodeInfo_Location{
			{Path: []int32{4, 0, 2, 300}},
			{Path: []int32{4}},
			{},
		}},
	})
	require.NoError(t, err)

	stats := plan.NewStats()
	require.NoError(t, plan.Scan(payload, stats))
	assert.Equal(t, []uint64{3, 5}, stats.Elements)
}

func TestBlockStatsPlan_MalformedPayload(t *testing.T) {
	plan, err := fireproto.CompileBlockStatsPlan(wellKnownBlock(t, "sf.ethereum.type.v2.Block"))
	require.NoError(t, err)
	stats := plan.NewStats()

	good := ethBlock(t, 2, 1, 1, 10)
	assert.Error(t, plan.Scan(good[:len(good)-5], stats))
	assert.Error(t, plan.Scan(protowire.AppendTag(nil, 3, protowire.BytesType), stats))
	assert.Error(t, plan.Scan([]byte{0xff}, stats))
}

// BenchmarkBlockStatsScan compares the single pass scan against a full decode of the same block.
func BenchmarkBlockStatsScan(b *testing.B) {
	md := wellKnownBlock(b, "sf.ethereum.type.v2.Block")
	plan, err := fireproto.CompileBlockStatsPlan(md)
	require.NoError(b, err)
	payload := ethBlock(b, 200, 10, 5, 30_000_000)
	b.SetBytes(int64(len(payload)))

	b.Run("scan", func(b *testing.B) {
		stats := plan.NewStats()
		b.ReportAllocs()
		for b.Loop() {
			require.NoError(b, plan.Scan(payload, stats))
		}
	})

	b.Run("unmarshal", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			require.NoError(b, proto.Unmarshal(payload, dynamicpb.NewMessage(md)))
		}
	})
}

// solanaBlock has `txs` transactions with `instructions` instructions, `inner` inner instruction
// groups of 2 instructions and `logs` log lines each.
func solanaBlock(t testing.TB, txs, instructions, inner, logs int) []byte {
	block := dynamicpb.NewMessage(wellKnownBlock(t, "sf.solana.type.v1.Block"))
	line := protoreflect.ValueOfString("Program 11111111111111111111111111111111 invoke [1] consumed 1234 of 200000")
	for range txs {
		trx := add(block, "transactions")
		message := add(add(trx, "transaction"), "message")
		for range instructions {
			set(add(message, "instructions"), "data", protoreflect.ValueOfBytes(make([]byte, 40)))
		}
		meta := add(trx, "meta")
		set(meta, "fee", protoreflect.ValueOfUint64(5000))
		set(meta, "compute_units_consumed", protoreflect.ValueOfUint64(150_000))
		for range inner {
			group := add(meta, "inner_instructions")
			for range 2 {
				set(add(group, "instructions"), "data", protoreflect.ValueOfBytes(make([]byte, 40)))
			}
		}
		list := meta.Mutable(meta.Descriptor().Fields().ByName("log_messages")).List()
		for range logs {
			list.Append(line)
		}
	}
	payload, err := proto.Marshal(block)
	require.NoError(t, err)
	return payload
}

// BenchmarkHeavyBlocks measures the scan on the heavy end of mainnet blocks against what the
// console reader already pays: base64 decoding and, for reference, a full decode.
func BenchmarkHeavyBlocks(b *testing.B) {
	blocks := []struct {
		name    string
		block   protoreflect.FullName
		payload []byte
	}{
		{"ethereum_400trx_4000calls_3000logs", "sf.ethereum.type.v2.Block", ethBlock(b, 400, 10, 8, 30_000_000)},
		{"solana_3000trx", "sf.solana.type.v1.Block", solanaBlock(b, 3000, 4, 2, 20)},
	}

	for _, blk := range blocks {
		md := wellKnownBlock(b, blk.block)
		plan, err := fireproto.CompileBlockStatsPlan(md)
		require.NoError(b, err)
		encoded := base64.StdEncoding.EncodeToString(blk.payload)

		b.Run(blk.name+"/scan", func(b *testing.B) {
			b.Logf("payload %d bytes", len(blk.payload))
			stats := plan.NewStats()
			b.ReportAllocs()
			for b.Loop() {
				require.NoError(b, plan.Scan(blk.payload, stats))
			}
		})
		b.Run(blk.name+"/base64_emmansun", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, err := emmansun.StdEncoding.DecodeString(encoded)
				require.NoError(b, err)
			}
		})
		b.Run(blk.name+"/base64_std", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, err := base64.StdEncoding.DecodeString(encoded)
				require.NoError(b, err)
			}
		})
		b.Run(blk.name+"/unmarshal", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				require.NoError(b, proto.Unmarshal(blk.payload, dynamicpb.NewMessage(md)))
			}
		})
	}
}

// BenchmarkRealBlock runs the heavy block benchmark on a real block, given as the protojson
// output of `firecore tools print` (`{"block": {"@type": ..., ...}}`) in $FIREPROTO_BENCH_BLOCK.
func BenchmarkRealBlock(b *testing.B) {
	path := os.Getenv("FIREPROTO_BENCH_BLOCK")
	if path == "" {
		b.Skip("FIREPROTO_BENCH_BLOCK not set")
	}

	content, err := os.ReadFile(path)
	require.NoError(b, err)
	var wrapper struct {
		Block map[string]json.RawMessage `json:"block"`
	}
	require.NoError(b, json.Unmarshal(content, &wrapper))
	var blockType string
	require.NoError(b, json.Unmarshal(wrapper.Block["@type"], &blockType))
	delete(wrapper.Block, "@type")
	blockJSON, err := json.Marshal(wrapper.Block)
	require.NoError(b, err)

	md := wellKnownBlock(b, protoreflect.FullName(strings.TrimPrefix(blockType, "type.googleapis.com/")))
	msg := dynamicpb.NewMessage(md)
	require.NoError(b, protojson.Unmarshal(blockJSON, msg))
	payload, err := proto.Marshal(msg)
	require.NoError(b, err)

	plan, err := fireproto.CompileBlockStatsPlan(md)
	require.NoError(b, err)
	stats := plan.NewStats()
	require.NoError(b, plan.Scan(payload, stats))
	b.Logf("%s payload %d bytes, elements %v %v, quantities %v %v", md.FullName(), len(payload), plan.ElementKinds(), stats.Elements, plan.QuantityKinds(), stats.Quantities)

	encoded := base64.StdEncoding.EncodeToString(payload)
	b.Run("scan", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			require.NoError(b, plan.Scan(payload, stats))
		}
	})
	b.Run("base64_emmansun", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, err := emmansun.StdEncoding.DecodeString(encoded)
			require.NoError(b, err)
		}
	})
	b.Run("unmarshal", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			require.NoError(b, proto.Unmarshal(payload, dynamicpb.NewMessage(md)))
		}
	})
}
