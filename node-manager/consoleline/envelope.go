package consoleline

import (
	"time"

	"github.com/streamingfast/bstream/iox"
)

// Envelope is what a protocol 4.0 block was decoded from, for a consumer storing the block
// without marshaling it again.
//
// Bytes is the serialized envelope (a pbbstream.Block) exactly as received. The payload of
// the block decoded from it aliases Bytes, so Bytes is read only and must outlive the block.
// Trailer is the byte range of the timings trailer (field 30) in Bytes, zero when absent, see
// [iox.ByteRange.Without] to write Bytes without it. ReceivedAt is when the full block was
// received, with the process monotonic clock reading.
type Envelope struct {
	Bytes      []byte
	Trailer    iox.ByteRange
	ReceivedAt time.Time
}
