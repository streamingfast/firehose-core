package mindreader

import (
	"testing"
	"time"

	pbbstream "github.com/streamingfast/bstream/pb/sf/bstream/v1"
	"github.com/streamingfast/firehose-core/node-manager/consoleline"
	"github.com/streamingfast/shutter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
