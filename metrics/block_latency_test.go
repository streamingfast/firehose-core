package metrics

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBlockLatency(t *testing.T) {
	latency := NewBlockLatency("test-component")

	latency.ObserveStage(StageStore, 3*time.Millisecond)

	// No gating: a block from 2 days ago is observed like any other
	now := time.Now()
	age := latency.ObserveAge(CheckpointPushed, now.Add(-48*time.Hour), now)
	assert.Equal(t, 48*time.Hour, age)
	latency.ObserveAge(CheckpointRead, now.Add(-time.Second), now)

	d := latency.ObserveNodeToReader(now, now.Add(2*time.Millisecond))
	assert.Equal(t, 2*time.Millisecond, d)

	assert.Equal(t, 1, testutil.CollectAndCount(blockStageDuration, "firehose_block_stage_duration_seconds"))
	assert.Equal(t, 2, testutil.CollectAndCount(blockAge, "firehose_block_age_seconds"))
	d = latency.ObserveFirstSeenToReader(now, now.Add(30*time.Millisecond))
	assert.Equal(t, 30*time.Millisecond, d)
	assert.Equal(t, 1, testutil.CollectAndCount(blockFirstSeenToReader, "firehose_block_node_first_seen_to_reader_received_seconds"))

	assert.Equal(t, 1, testutil.CollectAndCount(blockNodeToReader, "firehose_block_node_emitted_to_reader_received_seconds"))

	// Only component and stage/checkpoint labels
	observer, err := blockAge.GetMetricWithLabelValues("test-component", "pushed")
	require.NoError(t, err)
	assert.NotNil(t, observer)
	_, err = blockAge.GetMetricWithLabelValues("test-component", "pushed", "eth")
	assert.Error(t, err)
}

func TestBlockLatencyBuckets(t *testing.T) {
	assert.Equal(t, 0.0001, BlockStageBuckets[0])
	assert.Equal(t, 1.0, BlockStageBuckets[len(BlockStageBuckets)-1])
	assert.Equal(t, 0.01, BlockAgeBuckets[0])
	assert.Equal(t, 3600.0, BlockAgeBuckets[len(BlockAgeBuckets)-1])
}
