package firecore

import (
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/streamingfast/dmetrics"
	"github.com/streamingfast/firehose-core/fireproto"
	firecoreproto "github.com/streamingfast/firehose-core/proto"
	"go.uber.org/zap"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// wellKnownRegistry is built on first use only, it holds all embedded well-known protos.
var wellKnownRegistry = sync.OnceValues(func() (*firecoreproto.Registry, error) {
	return firecoreproto.NewRegistry(nil)
})

// findBlockDescriptor resolves the descriptor of block message `fullName` from the Go types linked
// in the binary first, then from the embedded well-known protos.
//
// It deliberately does not go through `Chain.BlockFactory`: the generic `firecore` binary returns
// a `*pbbstream.Block` there, and the console reader factory has no access to the chain anyway.
func findBlockDescriptor(fullName protoreflect.FullName) (protoreflect.MessageDescriptor, error) {
	if desc, err := protoregistry.GlobalFiles.FindDescriptorByName(fullName); err == nil {
		if md, ok := desc.(protoreflect.MessageDescriptor); ok {
			return md, nil
		}
	}

	registry, err := wellKnownRegistry()
	if err != nil {
		return nil, fmt.Errorf("well known registry: %w", err)
	}

	desc, err := registry.Files.FindDescriptorByName(fullName)
	if err != nil {
		return nil, err
	}
	md, ok := desc.(protoreflect.MessageDescriptor)
	if !ok {
		return nil, fmt.Errorf("%s is a %T, not a message", fullName, desc)
	}
	return md, nil
}

// blockStatsRecorder measures each block payload for the `firecore_block_*` metrics. Size is
// always known, element and quantity counts need a plan (see [fireproto.CompileBlockStatsPlan])
// which is resolved once, at `FIRE INIT`.
//
// Nothing in here may fail or crash the reader: INIT can be followed right away by blocks.
type blockStatsRecorder struct {
	logger *zap.Logger
	plan   *fireproto.BlockStatsPlan // nil when counting is disabled
	stats  *fireproto.BlockStats

	// elementRates and quantityRates follow the plan kinds, they feed the periodic stats log line
	elementRates  []*dmetrics.AvgRateCounter
	quantityRates []*dmetrics.AvgRateCounter

	scanFailed atomic.Bool
}

// newBlockStatsRecorder resolves the plan of `blockType` (a bare protobuf full name). Every
// problem is logged once here and leaves the recorder size-only.
func newBlockStatsRecorder(logger *zap.Logger, blockType string) *blockStatsRecorder {
	r := &blockStatsRecorder{logger: logger}

	md, err := findBlockDescriptor(protoreflect.FullName(blockType))
	if err != nil {
		logger.Info("block descriptor not found, only block size metrics will be recorded",
			zap.String("block_type", blockType), zap.Error(err))
		return r
	}

	plan, err := fireproto.CompileBlockStatsPlan(md)
	if err != nil {
		logger.Error("compiling block stats plan failed, element and quantity metrics are disabled",
			zap.String("block_type", blockType), zap.Error(err))
		return r
	}

	if plan.Empty() {
		logger.Info("no element or quantity known for block type, only block size metrics will be recorded",
			zap.String("block_type", blockType))
		return r
	}

	r.plan = plan
	r.stats = plan.NewStats()
	for _, kind := range plan.ElementKinds() {
		r.elementRates = append(r.elementRates, dmetrics.MustNewAvgRateCounter(1*time.Second, 30*time.Second, kind+"s"))
	}
	for _, kind := range plan.QuantityKinds() {
		r.quantityRates = append(r.quantityRates, dmetrics.MustNewAvgRateCounter(1*time.Second, 30*time.Second, kind))
	}

	logger.Info("block stats plan ready",
		zap.String("block_type", blockType),
		zap.Strings("elements", plan.ElementKinds()),
		zap.Strings("quantities", plan.QuantityKinds()),
	)
	return r
}

// record scans `payload` and observes the metrics: only full blocks feed `firecore_block_*`,
// partials have their own metrics.
func (r *blockStatsRecorder) record(payload []byte, partial bool) {
	size := float64(len(payload))
	if partial {
		PartialBlockSizeBytes.ObserveFloat64(size)
	} else {
		BlockSizeBytes.ObserveFloat64(size)
	}

	if r.plan == nil {
		return
	}

	if err := r.plan.Scan(payload, r.stats); err != nil {
		// Warn once, a node producing malformed payloads would flood the logs otherwise
		if r.scanFailed.CompareAndSwap(false, true) {
			r.logger.Warn("scanning block payload for stats failed, skipping stats for malformed blocks (reported once)", zap.Error(err))
		}
		return
	}

	elements, quantities := BlockElements, BlockQuantity
	if partial {
		elements, quantities = PartialBlockElements, PartialBlockQuantity
	}
	for i, kind := range r.plan.ElementKinds() {
		elements.ObserveFloat64(float64(r.stats.Elements[i]), kind)
	}
	for i, kind := range r.plan.QuantityKinds() {
		quantities.ObserveFloat64(float64(r.stats.Quantities[i]), kind)
	}

	// A partial's content is part of the full block, it is counted once, with the latter
	if !partial {
		for i, rate := range r.elementRates {
			rate.Add(r.stats.Elements[i])
		}
		for i, rate := range r.quantityRates {
			rate.Add(r.stats.Quantities[i])
		}
	}
}

// rateFields are the per kind rates (`transaction_rate`, `gas_rate`, ...) for the stats log line.
func (r *blockStatsRecorder) rateFields() (fields []zap.Field) {
	for i, kind := range r.plan.ElementKinds() {
		fields = append(fields, zap.Stringer(kind+"_rate", r.elementRates[i]))
	}
	for i, kind := range r.plan.QuantityKinds() {
		fields = append(fields, zap.Stringer(kind+"_rate", r.quantityRates[i]))
	}
	return fields
}

func (r *blockStatsRecorder) stop() {
	for _, rate := range slices.Concat(r.elementRates, r.quantityRates) {
		rate.Stop()
	}
}
