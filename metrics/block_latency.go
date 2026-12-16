package metrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/streamingfast/dmetrics"
)

// Block latency metric family, shared by every component that sees a block going through
// the Firehose stack (reader, relayer, firehose, substreams, smoke tests) so that names,
// labels and buckets cannot drift between them. The only labels are `component` and the
// stage or checkpoint, there is deliberately no chain label.

// Stage is a step a block goes through in a component, see [BlockLatency.ObserveStage].
type Stage string

const (
	StageDecode   Stage = "decode"
	StageStore    Stage = "store"
	StageCallback Stage = "callback"
	StagePush     Stage = "push"

	// StageNodeIntake is the node intake delay: first_seen_at to started_at, both set by the
	// tracer. It is not a duration inside a component but it belongs to the same stage family.
	StageNodeIntake Stage = "node_intake"
)

// Checkpoint is a point a block reaches in a component, see [BlockLatency.ObserveAge].
type Checkpoint string

const (
	CheckpointReceived  Checkpoint = "received"
	CheckpointRead      Checkpoint = "read"
	CheckpointStored    Checkpoint = "stored"
	CheckpointWrittenCB Checkpoint = "written_cb"
	CheckpointPushed    Checkpoint = "pushed"
)

// BlockStageBuckets are the fine buckets of the stage duration, 0.1 ms to 1 s.
var BlockStageBuckets = []float64{0.0001, 0.0002, 0.0005, 0.001, 0.002, 0.005, 0.01, 0.02, 0.05, 0.1, 0.2, 0.5, 1}

// BlockAgeBuckets are the wide buckets of the age of a block, 10 ms to 1 h.
var BlockAgeBuckets = []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 300, 600, 1800, 3600}

// BlockNodeToReaderBuckets are the small buckets of the node to reader leg, 0.1 ms to 1 s.
var BlockNodeToReaderBuckets = []float64{0.0001, 0.0005, 0.001, 0.002, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1}

var blockStageDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
	Name:    "firehose_block_stage_duration_seconds",
	Help:    "Duration of a step of the processing of a block in a component, measured with the monotonic clock (decode is measured from the block's received_at)",
	Buckets: BlockStageBuckets,
}, []string{"component", "stage"})

var blockAge = prometheus.NewHistogramVec(prometheus.HistogramOpts{
	Name:    "firehose_block_age_seconds",
	Help:    "Age of a block (now minus block timestamp) when it reaches a checkpoint of a component, every block is observed, no matter how old",
	Buckets: BlockAgeBuckets,
}, []string{"component", "checkpoint"})

// BlockFirstSeenToReaderBuckets are the buckets of the first_seen_at to reader leg, it also
// holds the execution of the block in the node so it goes up to 10 s.
var BlockFirstSeenToReaderBuckets = []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

var blockFirstSeenToReader = prometheus.NewHistogramVec(prometheus.HistogramOpts{
	Name:    "firehose_block_node_first_seen_to_reader_received_seconds",
	Help:    "Time between the block first_seen_at set by the tracer (earliest moment the node has the block) and its received_at set by the reader, only observed when first_seen_at is present",
	Buckets: BlockFirstSeenToReaderBuckets,
}, []string{"component"})

var blockNodeToReader = prometheus.NewHistogramVec(prometheus.HistogramOpts{
	Name:    "firehose_block_node_emitted_to_reader_received_seconds",
	Help:    "Time between the block emitted_at set by the tracer and its received_at set by the reader, only observed when emitted_at is present",
	Buckets: BlockNodeToReaderBuckets,
}, []string{"component"})

func init() {
	dmetrics.PrometheusRegister(blockStageDuration)
	dmetrics.PrometheusRegister(blockAge)
	dmetrics.PrometheusRegister(blockNodeToReader)
	dmetrics.PrometheusRegister(blockFirstSeenToReader)
}

// BlockLatency observes the block latency metric family for a given component, it only
// holds the label value so it is cheap and safe to create many of them.
type BlockLatency struct {
	component string
}

// NewBlockLatency creates the observer for the component (for example "reader").
func NewBlockLatency(component string) *BlockLatency {
	return &BlockLatency{component: component}
}

// ObserveStage records the duration of a stage. Give it durations computed from time.Time
// values carrying a monotonic clock reading (time.Now, time.Since) so wall clock changes
// cannot affect it.
func (b *BlockLatency) ObserveStage(stage Stage, duration time.Duration) {
	blockStageDuration.WithLabelValues(b.component, string(stage)).Observe(duration.Seconds())
}

// ObserveAge records the age of a block (now minus its timestamp) at a checkpoint and
// returns it. There is no gating: old blocks (catching up, replay) are observed too and
// dashboards decide what is live.
func (b *BlockLatency) ObserveAge(checkpoint Checkpoint, blockTime, now time.Time) time.Duration {
	age := now.Sub(blockTime)
	blockAge.WithLabelValues(b.component, string(checkpoint)).Observe(age.Seconds())
	return age
}

// ObserveNodeToReader records received_at minus emitted_at, both wall clock readings taken
// on two processes so the result is as good as their clock synchronization.
func (b *BlockLatency) ObserveNodeToReader(emittedAt, receivedAt time.Time) time.Duration {
	d := receivedAt.Sub(emittedAt)
	blockNodeToReader.WithLabelValues(b.component).Observe(d.Seconds())
	return d
}

// ObserveFirstSeenToReader records received_at minus first_seen_at, the whole node to reader
// leg including the intake delay and the execution of the block. Same clock caveat as
// [BlockLatency.ObserveNodeToReader].
func (b *BlockLatency) ObserveFirstSeenToReader(firstSeenAt, receivedAt time.Time) time.Duration {
	d := receivedAt.Sub(firstSeenAt)
	blockFirstSeenToReader.WithLabelValues(b.component).Observe(d.Seconds())
	return d
}
