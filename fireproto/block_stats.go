package fireproto

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// BlockStatsPlan tells [BlockStatsPlan.Scan] which fields of a serialized block to count
// (elements) or sum (quantities), without ever decoding the block.
//
// It is a tree keyed by field number: a node is a message, an entry is one field of it that is
// either counted, summed, descended into, or a combination of those. Kinds are singular labels
// ("transaction", "log", "gas", ...), each one is bound to a single field of the block.
//
// A plan is built from a [BlockStatsPlanBuilder]; where its entries come from (built-in table
// today, field annotations later) is of no concern to the scanner.
type BlockStatsPlan struct {
	root          *planNode
	elementKinds  []string
	quantityKinds []string
}

// BlockStats are the counts and sums of one scanned payload, slices are indexed like
// [BlockStatsPlan.ElementKinds] and [BlockStatsPlan.QuantityKinds].
type BlockStats struct {
	Elements   []uint64
	Quantities []uint64
}

type planNode struct {
	// entries sorted by field number, a message has few planned fields so a linear scan
	// beats a map lookup.
	entries []*planEntry
}

type planEntry struct {
	number   protowire.Number
	element  int // index in element kinds, -1 when the field is not counted
	quantity int // index in quantity kinds, -1 when the field is not summed
	// scalar is set for counted numeric fields, whose repeated values can be packed in a
	// single length-delimited record; valueType is the wire type of one value.
	scalar    bool
	valueType protowire.Type
	child     *planNode
}

func (n *planNode) find(number protowire.Number) *planEntry {
	for _, e := range n.entries {
		if e.number == number {
			return e
		}
	}
	return nil
}

// Empty is true when the plan counts nothing, scanning is then pointless.
func (p *BlockStatsPlan) Empty() bool {
	return p == nil || (len(p.elementKinds) == 0 && len(p.quantityKinds) == 0)
}

// ElementKinds are the labels of [BlockStats.Elements], in order.
func (p *BlockStatsPlan) ElementKinds() []string { return p.elementKinds }

// QuantityKinds are the labels of [BlockStats.Quantities], in order.
func (p *BlockStatsPlan) QuantityKinds() []string { return p.quantityKinds }

// NewStats allocates a [BlockStats] sized for this plan, to be reused across [BlockStatsPlan.Scan] calls.
func (p *BlockStatsPlan) NewStats() *BlockStats {
	return &BlockStats{
		Elements:   make([]uint64, len(p.elementKinds)),
		Quantities: make([]uint64, len(p.quantityKinds)),
	}
}

// Scan walks the serialized block `payload` once and fills `into` (reset first, it must come
// from [BlockStatsPlan.NewStats]). It does not allocate: fields outside the plan are skipped
// without being decoded and only messages along a planned path are entered.
//
// On a malformed payload an error is returned and `into` holds partial values that must be ignored.
func (p *BlockStatsPlan) Scan(payload []byte, into *BlockStats) error {
	clear(into.Elements)
	clear(into.Quantities)
	return p.root.scan(payload, into)
}

func (n *planNode) scan(b []byte, into *BlockStats) error {
	for len(b) > 0 {
		number, typ, tagLen := protowire.ConsumeTag(b)
		if tagLen < 0 {
			return protowire.ParseError(tagLen)
		}
		b = b[tagLen:]

		e := n.find(number)
		if e == nil {
			valueLen := protowire.ConsumeFieldValue(number, typ, b)
			if valueLen < 0 {
				return protowire.ParseError(valueLen)
			}
			b = b[valueLen:]
			continue
		}

		switch typ {
		case protowire.BytesType:
			v, valueLen := protowire.ConsumeBytes(b)
			if valueLen < 0 {
				return protowire.ParseError(valueLen)
			}
			b = b[valueLen:]

			if e.element >= 0 {
				if e.scalar {
					into.Elements[e.element] += countPacked(v, e.valueType)
				} else {
					into.Elements[e.element]++
				}
			}
			if e.child != nil {
				if err := e.child.scan(v, into); err != nil {
					return err
				}
			}

		case protowire.VarintType, protowire.Fixed32Type, protowire.Fixed64Type:
			var v uint64
			var valueLen int
			switch typ {
			case protowire.VarintType:
				v, valueLen = protowire.ConsumeVarint(b)
			case protowire.Fixed32Type:
				var v32 uint32
				v32, valueLen = protowire.ConsumeFixed32(b)
				v = uint64(v32)
			default:
				v, valueLen = protowire.ConsumeFixed64(b)
			}
			if valueLen < 0 {
				return protowire.ParseError(valueLen)
			}
			b = b[valueLen:]

			if e.element >= 0 {
				into.Elements[e.element]++
			}
			if e.quantity >= 0 {
				into.Quantities[e.quantity] += v
			}

		default: // groups, never used by a planned field
			valueLen := protowire.ConsumeFieldValue(number, typ, b)
			if valueLen < 0 {
				return protowire.ParseError(valueLen)
			}
			b = b[valueLen:]
		}
	}
	return nil
}

// countPacked counts the values of a packed repeated scalar of wire type `valueType`.
func countPacked(b []byte, valueType protowire.Type) uint64 {
	switch valueType {
	case protowire.Fixed32Type:
		return uint64(len(b) / 4)
	case protowire.Fixed64Type:
		return uint64(len(b) / 8)
	default: // varint: the last byte of each value has no continuation bit
		var count uint64
		for _, c := range b {
			if c < 0x80 {
				count++
			}
		}
		return count
	}
}

// BlockStatsPlanBuilder assembles a [BlockStatsPlan] for one message type, rooted at a block
// descriptor. Entries are given either by dotted field names ([BlockStatsPlanBuilder.AddElement])
// or by the already resolved field chain ([BlockStatsPlanBuilder.AddElementFields]), the latter is
// what an annotation walker feeds.
type BlockStatsPlanBuilder struct {
	root protoreflect.MessageDescriptor
	plan *BlockStatsPlan
	// boundFields guards that a kind and a field are tied together only once
	boundFields map[string]string
}

// NewBlockStatsPlanBuilder starts a plan for the given block message.
func NewBlockStatsPlanBuilder(block protoreflect.MessageDescriptor) *BlockStatsPlanBuilder {
	return &BlockStatsPlanBuilder{
		root:        block,
		plan:        &BlockStatsPlan{root: &planNode{}},
		boundFields: map[string]string{},
	}
}

// AddElement counts the occurrences of the repeated field at `path` (dotted field names from the
// block, e.g. "transaction_traces.calls") under label `kind`.
func (b *BlockStatsPlanBuilder) AddElement(kind, path string) error {
	fields, err := b.resolve(path)
	if err != nil {
		return fmt.Errorf("element %q: %w", kind, err)
	}
	return b.AddElementFields(kind, fields)
}

// AddQuantity sums the unsigned integer field at `path` under label `kind`.
func (b *BlockStatsPlanBuilder) AddQuantity(kind, path string) error {
	fields, err := b.resolve(path)
	if err != nil {
		return fmt.Errorf("quantity %q: %w", kind, err)
	}
	return b.AddQuantityFields(kind, fields)
}

// AddElementFields is [BlockStatsPlanBuilder.AddElement] for a resolved chain of fields starting
// at the block, the last one must be repeated.
func (b *BlockStatsPlanBuilder) AddElementFields(kind string, fields []protoreflect.FieldDescriptor) error {
	last, err := b.checkChain(kind, fields)
	if err != nil {
		return fmt.Errorf("element %q: %w", kind, err)
	}
	if !last.IsList() {
		return fmt.Errorf("element %q: field %s is not repeated", kind, last.FullName())
	}

	idx := slices.Index(b.plan.elementKinds, kind)
	if idx < 0 {
		idx = len(b.plan.elementKinds)
		b.plan.elementKinds = append(b.plan.elementKinds, kind)
	}

	e, err := b.entryFor("element", kind, fields)
	if err != nil {
		return err
	}
	e.element = idx
	switch last.Kind() {
	case protoreflect.Int32Kind, protoreflect.Int64Kind, protoreflect.Uint32Kind, protoreflect.Uint64Kind,
		protoreflect.Sint32Kind, protoreflect.Sint64Kind, protoreflect.BoolKind, protoreflect.EnumKind:
		e.scalar, e.valueType = true, protowire.VarintType
	case protoreflect.Fixed32Kind, protoreflect.Sfixed32Kind, protoreflect.FloatKind:
		e.scalar, e.valueType = true, protowire.Fixed32Type
	case protoreflect.Fixed64Kind, protoreflect.Sfixed64Kind, protoreflect.DoubleKind:
		e.scalar, e.valueType = true, protowire.Fixed64Type
	}
	return nil
}

// AddQuantityFields is [BlockStatsPlanBuilder.AddQuantity] for a resolved chain of fields starting
// at the block, the last one must be a singular unsigned integer.
func (b *BlockStatsPlanBuilder) AddQuantityFields(kind string, fields []protoreflect.FieldDescriptor) error {
	last, err := b.checkChain(kind, fields)
	if err != nil {
		return fmt.Errorf("quantity %q: %w", kind, err)
	}
	switch last.Kind() {
	case protoreflect.Uint32Kind, protoreflect.Uint64Kind, protoreflect.Fixed32Kind, protoreflect.Fixed64Kind:
	default:
		return fmt.Errorf("quantity %q: field %s is %s, only unsigned integers are supported", kind, last.FullName(), last.Kind())
	}
	if last.IsList() {
		return fmt.Errorf("quantity %q: field %s is repeated, only singular fields are supported", kind, last.FullName())
	}

	idx := slices.Index(b.plan.quantityKinds, kind)
	if idx < 0 {
		idx = len(b.plan.quantityKinds)
		b.plan.quantityKinds = append(b.plan.quantityKinds, kind)
	}

	e, err := b.entryFor("quantity", kind, fields)
	if err != nil {
		return err
	}
	e.quantity = idx
	return nil
}

// Build returns the plan, the builder must not be used afterwards.
func (b *BlockStatsPlanBuilder) Build() *BlockStatsPlan { return b.plan }

func (b *BlockStatsPlanBuilder) resolve(path string) ([]protoreflect.FieldDescriptor, error) {
	md := b.root
	var fields []protoreflect.FieldDescriptor
	for name := range strings.SplitSeq(path, ".") {
		if md == nil {
			return nil, fmt.Errorf("path %q: %s is not a message", path, fields[len(fields)-1].FullName())
		}
		fd := md.Fields().ByName(protoreflect.Name(name))
		if fd == nil {
			return nil, fmt.Errorf("path %q: no field %q in %s", path, name, md.FullName())
		}
		fields = append(fields, fd)
		md = fd.Message()
	}
	return fields, nil
}

// checkChain validates the chain is connected from the block and returns its last field.
func (b *BlockStatsPlanBuilder) checkChain(kind string, fields []protoreflect.FieldDescriptor) (protoreflect.FieldDescriptor, error) {
	if kind == "" {
		return nil, errors.New("empty kind")
	}
	if len(fields) == 0 {
		return nil, errors.New("empty path")
	}
	parent := b.root
	for i, fd := range fields {
		if fd.ContainingMessage().FullName() != parent.FullName() {
			return nil, fmt.Errorf("field %s is not a field of %s", fd.FullName(), parent.FullName())
		}
		if i < len(fields)-1 {
			if fd.Message() == nil {
				return nil, fmt.Errorf("field %s is not a message, cannot descend into it", fd.FullName())
			}
			parent = fd.Message()
		}
	}
	return fields[len(fields)-1], nil
}

// entryFor walks (creating as needed) the nodes along `fields` and returns the entry of the last one.
func (b *BlockStatsPlanBuilder) entryFor(what, kind string, fields []protoreflect.FieldDescriptor) (*planEntry, error) {
	last := fields[len(fields)-1]
	key := what + ":" + string(last.FullName())
	if bound, found := b.boundFields[key]; found && bound != kind {
		return nil, fmt.Errorf("%s %q: field %s already counted as %q", what, kind, last.FullName(), bound)
	}
	b.boundFields[key] = kind

	node := b.plan.root
	var e *planEntry
	for i, fd := range fields {
		e = node.find(fd.Number())
		if e == nil {
			e = &planEntry{number: fd.Number(), element: -1, quantity: -1}
			node.entries = append(node.entries, e)
			slices.SortFunc(node.entries, func(a, b *planEntry) int { return cmp.Compare(a.number, b.number) })
		}
		if i < len(fields)-1 {
			if e.child == nil {
				e.child = &planNode{}
			}
			node = e.child
		}
	}
	return e, nil
}
