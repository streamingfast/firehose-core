package fireproto

import (
	"fmt"

	"google.golang.org/protobuf/reflect/protoreflect"
)

type blockStatsPath struct{ kind, path string }

type blockStatsEntries struct {
	elements   []blockStatsPath
	quantities []blockStatsPath
}

// builtinBlockStats is the stats plan of the chains whose protos do not carry annotations yet,
// keyed by block message full name with paths made of field names. Entries are deleted as the
// protos get annotated, and annotations will feed the same [BlockStatsPlanBuilder].
//
// Every entry is checked against the embedded well-known descriptors by a unit test.
var builtinBlockStats = map[protoreflect.FullName]blockStatsEntries{
	"sf.ethereum.type.v2.Block": {
		elements: []blockStatsPath{
			{"transaction", "transaction_traces"},
			{"call", "transaction_traces.calls"},
			// Receipt logs exist in BASE and EXTENDED blocks, `calls.logs` would count them twice
			{"log", "transaction_traces.receipt.logs"},
		},
		quantities: []blockStatsPath{
			{"gas", "header.gas_used"},
		},
	},
	"sf.solana.type.v1.Block": {
		elements: []blockStatsPath{
			{"transaction", "transactions"},
			{"instruction", "transactions.transaction.message.instructions"},
			{"inner_instruction", "transactions.meta.inner_instructions.instructions"},
			{"log", "transactions.meta.log_messages"},
		},
		quantities: []blockStatsPath{
			{"compute_unit", "transactions.meta.compute_units_consumed"},
			{"fee", "transactions.meta.fee"},
		},
	},
}

// CompileBlockStatsPlan builds the [BlockStatsPlan] of the block message `md`. A block type
// without any known element or quantity yields an empty plan ([BlockStatsPlan.Empty]), not an error.
// An error means the built-in table does not match the descriptor.
func CompileBlockStatsPlan(md protoreflect.MessageDescriptor) (*BlockStatsPlan, error) {
	builder := NewBlockStatsPlanBuilder(md)

	entries := builtinBlockStats[md.FullName()]
	for _, e := range entries.elements {
		if err := builder.AddElement(e.kind, e.path); err != nil {
			return nil, fmt.Errorf("%s: %w", md.FullName(), err)
		}
	}
	for _, q := range entries.quantities {
		if err := builder.AddQuantity(q.kind, q.path); err != nil {
			return nil, fmt.Errorf("%s: %w", md.FullName(), err)
		}
	}

	return builder.Build(), nil
}
