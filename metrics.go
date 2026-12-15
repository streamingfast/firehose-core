package firecore

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/streamingfast/dmetrics"
)

func RegisterMetrics() {
	metrics.Register()
}

var metrics = dmetrics.NewSet()

// ConsoleReaderBlockReadCount is deprecated in favour of [BlockReadTotal], same value.
var ConsoleReaderBlockReadCount = metrics.NewCounter("firecore_console_reader_block_read_count", "Number of blocks read by the console reader. Deprecated: use firecore_block_read_total")

// BlockReadTotal counts every block read by the console reader.
var BlockReadTotal = metrics.NewCounter("firecore_block_read_total", "Number of blocks read by the console reader")

// BlockParseDurationSeconds is the wall clock time spent parsing and building one block out of its
// "FIRE BLOCK" line, including the payload decoding and the stats scan. 10 µs .. ~1.3 s.
var BlockParseDurationSeconds = metrics.NewHistogramCustomBuckets("firecore_block_parse_duration_seconds", prometheus.ExponentialBuckets(10e-6, 2, 18), "Time spent parsing and building a block from its console line, in seconds")

// Per block statistics measured on the raw payload by the console reader, a histogram's `_sum` is
// the total so no separate counters, e.g. `rate(firecore_block_elements_sum{kind="transaction"}[1m])`.
// `firecore_block_*` is recorded for full blocks only, partial blocks (protocol 3.1) have their own.
var (
	// 1 KiB .. 128 MiB
	sizeBuckets = prometheus.ExponentialBuckets(1<<10, 2, 18)
	// 1 .. 131k elements
	elementBuckets = prometheus.ExponentialBuckets(1, 2, 18)
	// 1k .. ~1G, covers gas up to hundreds of millions and Solana compute units up to 50M+
	quantityBuckets = prometheus.ExponentialBuckets(1_000, 2, 21)

	kindLabel = []string{"kind"}

	BlockSizeBytes = metrics.NewHistogramCustomBuckets("firecore_block_size_bytes", sizeBuckets, "Size in bytes of the block payload, full blocks only")
	BlockElements  = metrics.NewHistogramVecCustomBuckets("firecore_block_elements", kindLabel, elementBuckets, "Number of elements of a kind (transaction, call, log, ...) per block, full blocks only")
	BlockQuantity  = metrics.NewHistogramVecCustomBuckets("firecore_block_quantity", kindLabel, quantityBuckets, "Summed value of a quantity kind (gas, compute_unit, ...) per block, full blocks only")

	PartialBlockSizeBytes = metrics.NewHistogramCustomBuckets("firecore_partial_block_size_bytes", sizeBuckets, "Size in bytes of the partial block payload")
	PartialBlockElements  = metrics.NewHistogramVecCustomBuckets("firecore_partial_block_elements", kindLabel, elementBuckets, "Number of elements of a kind per partial block")
	PartialBlockQuantity  = metrics.NewHistogramVecCustomBuckets("firecore_partial_block_quantity", kindLabel, quantityBuckets, "Summed value of a quantity kind per partial block")
)
