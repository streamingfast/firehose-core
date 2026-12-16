package mindreader

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/streamingfast/bstream"
	pbbstream "github.com/streamingfast/bstream/pb/sf/bstream/v1"
	"github.com/streamingfast/dstore"
	"github.com/streamingfast/firehose-core/node-manager/consoleline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestArchiver_StoreBlockEnvelope_ByteIdentical(t *testing.T) {
	tests := []struct {
		name         string
		trailerFirst bool
		trailer      bool
		payloadSize  int
	}{
		{name: "trailer last", trailer: true, payloadSize: 1000},
		{name: "trailer first (two segments)", trailer: true, trailerFirst: true, payloadSize: 1000},
		{name: "no trailer", payloadSize: 1000},
		{name: "empty payload", trailer: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			payload := make([]byte, test.payloadSize)
			rand.NewChaCha8([32]byte{1}).Read(payload)

			block := newTimedBlock(10, payload)
			if !test.trailer {
				block.Trailer = nil
			}
			decoded, envelope := envelopeOf(t, block, test.trailerFirst)

			store := dstore.NewMockStore(nil)
			require.NoError(t, newTestArchiver(store).StoreBlockEnvelope(t.Context(), decoded, envelope))

			name := bstream.BlockFileNameWithSuffix(decoded, "test")
			require.Contains(t, store.Files, name)
			assert.Equal(t, expectedOneBlockFile(t, block), store.Files[name])

			// Same file out of the existing path, which is what redundant readers must agree on
			viaMarshal := dstore.NewMockStore(nil)
			require.NoError(t, newTestArchiver(viaMarshal).StoreBlock(t.Context(), block))
			assert.Equal(t, viaMarshal.Files[name], store.Files[name])

			// The file reads back with bstream's reader, without timings, payload intact
			reader, err := bstream.NewDBinBlockReader(bytes.NewReader(store.Files[name]))
			require.NoError(t, err)
			readBack, err := reader.Read()
			require.NoError(t, err)
			assert.Nil(t, readBack.Trailer)
			assert.Equal(t, block.Number, readBack.Number)
			assert.Equal(t, block.Id, readBack.Id)
			assert.True(t, bytes.Equal(payload, readBack.Payload.Value))
		})
	}
}

func TestArchiver_StoreBlockEnvelope_Skips(t *testing.T) {
	store := dstore.NewMockStore(nil)
	archiver := NewArchiver(100, "test", store, dstore.NewMockStore(nil), testLogger, testTracer)

	below, envelope := envelopeOf(t, newTimedBlock(10, []byte("x")), false)
	require.NoError(t, archiver.StoreBlockEnvelope(t.Context(), below, envelope))

	partialBlock := newTimedBlock(200, []byte("x"))
	partialBlock.PartialIndex = 1
	partial, envelope := envelopeOf(t, partialBlock, false)
	require.NoError(t, archiver.StoreBlockEnvelope(t.Context(), partial, envelope))

	assert.Empty(t, store.Files)
}

// A block stored by marshaling (3.x, or modified after it was read) never carries timings,
// and keeps them in memory for the live path.
func TestArchiver_StoreBlock_DropsTimings(t *testing.T) {
	block := newTimedBlock(10, []byte("payload"))
	trailer := block.Trailer

	store := dstore.NewMockStore(nil)
	require.NoError(t, newTestArchiver(store).StoreBlock(t.Context(), block))

	assert.Same(t, trailer, block.Trailer)
	assert.Equal(t, expectedOneBlockFile(t, block), store.Files[bstream.BlockFileNameWithSuffix(block, "test")])
}

// Cost of storing a block, from its envelope and by marshaling it, to a local store.
func BenchmarkArchiver_Store(b *testing.B) {
	sizes := []struct {
		name string
		size int
	}{{"350KB", 350 << 10}, {"2.3MB", 2300 << 10}, {"100MB", 100 << 20}}

	for _, size := range sizes {
		payload := make([]byte, size.size)
		rand.NewChaCha8([32]byte{2}).Read(payload)
		block := newTimedBlock(10, payload)
		decoded, envelope := envelopeOf(b, block, false)

		for _, mode := range []string{"envelope", "marshal"} {
			b.Run(size.name+"/"+mode, func(b *testing.B) {
				store, err := dstore.NewStore(b.TempDir(), "dbin", "", false)
				require.NoError(b, err)
				archiver := newTestArchiver(store)

				b.SetBytes(int64(len(envelope.Bytes)))
				for b.Loop() {
					if mode == "envelope" {
						err = archiver.StoreBlockEnvelope(b.Context(), decoded, envelope)
					} else {
						err = archiver.StoreBlock(b.Context(), decoded)
					}
					require.NoError(b, err)
				}
			})
		}
	}
}

const testTypeURL = "type.googleapis.com/sf.test.type.v1.Block"

func newTimedBlock(num uint64, payload []byte) *pbbstream.Block {
	return &pbbstream.Block{
		Number:    num,
		Id:        fmt.Sprintf("h%d", num),
		ParentId:  fmt.Sprintf("h%d", num-1),
		ParentNum: num - 1,
		Timestamp: timestamppb.New(time.Unix(1700000000, int64(num))),
		LibNum:    num - 5,
		Payload:   &anypb.Any{TypeUrl: testTypeURL, Value: payload},
		Trailer: &pbbstream.BlockTrailer{Timings: &pbbstream.BlockTimings{
			StartedAt: timestamppb.New(time.Unix(1700000000, 1)),
			EmittedAt: timestamppb.New(time.Unix(1700000000, 2)),
		}},
	}
}

// envelopeOf marshals the block as a tracer would and decodes it back like the console reader.
// With trailerFirst, the timings trailer is moved in front of every other field (not canonical).
func envelopeOf(t testing.TB, block *pbbstream.Block, trailerFirst bool) (*pbbstream.Block, *consoleline.Envelope) {
	t.Helper()

	data, err := proto.Marshal(block)
	require.NoError(t, err)

	if trailerFirst {
		withoutTrailer := proto.Clone(block).(*pbbstream.Block)
		withoutTrailer.Trailer = nil
		rest, err := proto.Marshal(withoutTrailer)
		require.NoError(t, err)

		trailer, err := proto.Marshal(block.Trailer)
		require.NoError(t, err)

		data = protowire.AppendTag(nil, 30, protowire.BytesType)
		data = protowire.AppendBytes(data, trailer)
		data = append(data, rest...)
	}

	decoded := &pbbstream.Block{}
	trailerRange, err := decoded.UnmarshalZeroCopy(data)
	require.NoError(t, err)

	return decoded, &consoleline.Envelope{Bytes: data, Trailer: trailerRange}
}

func newTestArchiver(store dstore.Store) *Archiver {
	return NewArchiver(1, "test", store, dstore.NewMockStore(nil), testLogger, testTracer)
}

// expectedOneBlockFile is the file the existing marshaling path (bstream's dbin writer) writes
// for the block with its timings cleared.
func expectedOneBlockFile(t testing.TB, block *pbbstream.Block) []byte {
	t.Helper()

	cleared := proto.Clone(block).(*pbbstream.Block)
	cleared.Trailer = nil

	out := &bytes.Buffer{}
	writer, err := bstream.NewDBinBlockWriter(out)
	require.NoError(t, err)
	require.NoError(t, writer.Write(cleared))

	return out.Bytes()
}
