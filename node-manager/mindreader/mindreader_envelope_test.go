package mindreader

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	pbbstream "github.com/streamingfast/bstream/pb/sf/bstream/v1"
	"github.com/streamingfast/firehose-core/node-manager/consoleline"
	"github.com/streamingfast/shutter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type envelopeTestReader struct {
	block    *pbbstream.Block
	envelope *consoleline.Envelope
}

func (r *envelopeTestReader) ReadBlock() (*pbbstream.Block, error) { return r.block, nil }
func (r *envelopeTestReader) Done() <-chan interface{}             { return nil }
func (r *envelopeTestReader) ReadBlockEnvelope() (*pbbstream.Block, *consoleline.Envelope, error) {
	return r.block, r.envelope, nil
}

func TestMindReaderPlugin_ReadOneMessage_Envelope(t *testing.T) {
	tests := []struct {
		name           string
		libNum         uint64
		expectEnvelope bool
	}{
		{name: "block unchanged keeps its envelope", libNum: 5, expectEnvelope: true},
		// Clamped lib_num changes the block, the stored bytes would not match it anymore
		{name: "clamped lib_num drops the envelope", libNum: 500, expectEnvelope: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			source := newTimedBlock(10, []byte("payload"))
			source.LibNum = test.libNum
			block, envelope := envelopeOf(t, source, false)
			envelope.ReceivedAt = time.Now()

			plugin := &MindReaderPlugin{
				Shutter:       shutter.New(),
				consoleReader: &envelopeTestReader{block: block, envelope: envelope},
				zlogger:       testLogger,
			}

			blocks := make(chan *readBlock, 1)
			require.NoError(t, plugin.readOneMessage(blocks))

			item := <-blocks
			assert.Same(t, block, item.block)
			assert.Equal(t, envelope.ReceivedAt, item.receivedAt)
			if test.expectEnvelope {
				assert.Same(t, envelope, item.envelope)
			} else {
				assert.Nil(t, item.envelope)
			}
		})
	}
}

// histogramSamples is the number of observations of a histogram of the default registry for
// the reader component (label stage, when given).
func histogramSamples(t *testing.T, name, stage string) uint64 {
	t.Helper()

	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)

	var count uint64
	for _, family := range families {
		if family.GetName() != name {
			continue
		}

		for _, metric := range family.GetMetric() {
			labels := map[string]string{}
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}

			if labels["component"] == "reader" && (stage == "" || labels["stage"] == stage) {
				count += metric.GetHistogram().GetSampleCount()
			}
		}
	}
	return count
}

func TestMindReaderPlugin_ObserveNodeToReader(t *testing.T) {
	ts := func(offset time.Duration) *timestamppb.Timestamp {
		return timestamppb.New(time.Unix(1700000000, 0).Add(offset))
	}
	receivedAt := time.Unix(1700000000, 0).Add(50 * time.Millisecond)

	tests := []struct {
		name                                  string
		timings                               *pbbstream.BlockTimings
		emittedLeg, firstSeenLeg, intakeStage uint64
	}{
		{name: "everything", timings: &pbbstream.BlockTimings{FirstSeenAt: ts(0), StartedAt: ts(5 * time.Millisecond), EmittedAt: ts(20 * time.Millisecond)}, emittedLeg: 1, firstSeenLeg: 1, intakeStage: 1},
		{name: "first seen equals started (fallback)", timings: &pbbstream.BlockTimings{FirstSeenAt: ts(5 * time.Millisecond), StartedAt: ts(5 * time.Millisecond), EmittedAt: ts(20 * time.Millisecond)}, emittedLeg: 1, firstSeenLeg: 1, intakeStage: 1},
		{name: "no first seen", timings: &pbbstream.BlockTimings{StartedAt: ts(5 * time.Millisecond), EmittedAt: ts(20 * time.Millisecond)}, emittedLeg: 1},
		{name: "first seen without started", timings: &pbbstream.BlockTimings{FirstSeenAt: ts(0)}, firstSeenLeg: 1},
		{name: "no timings"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			plugin := &MindReaderPlugin{zlogger: testLogger}
			block := newTimedBlock(10, []byte("p"))
			block.Trailer = &pbbstream.BlockTrailer{Timings: test.timings}

			emitted := histogramSamples(t, "firehose_block_node_emitted_to_reader_received_seconds", "")
			firstSeen := histogramSamples(t, "firehose_block_node_first_seen_to_reader_received_seconds", "")
			intake := histogramSamples(t, "firehose_block_stage_duration_seconds", "node_intake")

			plugin.observeNodeToReader(block, receivedAt)

			assert.Equal(t, emitted+test.emittedLeg, histogramSamples(t, "firehose_block_node_emitted_to_reader_received_seconds", ""))
			assert.Equal(t, firstSeen+test.firstSeenLeg, histogramSamples(t, "firehose_block_node_first_seen_to_reader_received_seconds", ""))
			assert.Equal(t, intake+test.intakeStage, histogramSamples(t, "firehose_block_stage_duration_seconds", "node_intake"))
		})
	}
}
