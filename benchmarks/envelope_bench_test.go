package benchmarks

import (
	"fmt"
	"math/rand"
	"testing"
	"unsafe"

	pbbstream "github.com/streamingfast/bstream/pb/sf/bstream/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func envelopeBytes(size int) []byte {
	payload := make([]byte, size)
	rand.New(rand.NewSource(1)).Read(payload)
	data, _ := proto.Marshal(&pbbstream.Block{
		Number: 21_000_000, Id: "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		ParentId: "0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", ParentNum: 20_999_999,
		Timestamp: timestamppb.Now(), LibNum: 20_999_900,
		Payload: &anypb.Any{TypeUrl: "type.googleapis.com/sf.ethereum.type.v2.Block", Value: payload},
	})
	return data
}

// wireUnmarshal decodes a pbbstream.Block by hand, payload.value aliases data (zero copy).
func wireUnmarshal(data []byte, b *pbbstream.Block) error {
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return protowire.ParseError(n)
		}
		data = data[n:]
		switch {
		case typ == protowire.VarintType:
			v, n := protowire.ConsumeVarint(data)
			if n < 0 {
				return protowire.ParseError(n)
			}
			data = data[n:]
			switch num {
			case 1:
				b.Number = v
			case 5:
				b.LibNum = v
			case 10:
				b.ParentNum = v
			case 12:
				b.PartialIndex = int32(v)
			case 13:
				b.LastPartial = v != 0
			}
		case typ == protowire.BytesType:
			v, n := protowire.ConsumeBytes(data)
			if n < 0 {
				return protowire.ParseError(n)
			}
			data = data[n:]
			switch num {
			case 2:
				b.Id = string(v)
			case 3:
				b.ParentId = string(v)
			case 4, 14, 15:
				ts := &timestamppb.Timestamp{}
				if err := proto.Unmarshal(v, ts); err != nil {
					return err
				}
				if num == 4 {
					b.Timestamp = ts
				}
			case 11:
				any := &anypb.Any{}
				for len(v) > 0 {
					fnum, ftyp, fn := protowire.ConsumeTag(v)
					if fn < 0 {
						return protowire.ParseError(fn)
					}
					v = v[fn:]
					if ftyp != protowire.BytesType {
						return fmt.Errorf("unexpected wire type")
					}
					bytes, bn := protowire.ConsumeBytes(v)
					if bn < 0 {
						return protowire.ParseError(bn)
					}
					v = v[bn:]
					switch fnum {
					case 1:
						any.TypeUrl = string(bytes)
					case 2:
						any.Value = bytes // alias
					}
				}
				b.Payload = any
			}
		default:
			n := protowire.ConsumeFieldValue(num, typ, data)
			if n < 0 {
				return protowire.ParseError(n)
			}
			data = data[n:]
		}
	}
	return nil
}

func TestWireUnmarshalMatchesAndAliases(t *testing.T) {
	data := envelopeBytes(1 << 20)
	want := &pbbstream.Block{}
	require.NoError(t, proto.Unmarshal(data, want))
	got := &pbbstream.Block{}
	require.NoError(t, wireUnmarshal(data, got))
	require.True(t, proto.Equal(want, got))
	start := uintptr(unsafe.Pointer(&data[0]))
	p := uintptr(unsafe.Pointer(&got.Payload.Value[0]))
	require.True(t, p >= start && p < start+uintptr(len(data)), "payload does not alias input")
}

func BenchmarkEnvelopeUnmarshal(b *testing.B) {
	for _, size := range []int{350 * 1024, 2300 * 1024, 100 << 20} {
		data := envelopeBytes(size)
		b.Run(fmt.Sprintf("copy/payload=%dKiB", size/1024), func(b *testing.B) {
			b.SetBytes(int64(len(data)))
			b.ReportAllocs()
			for b.Loop() {
				blk := &pbbstream.Block{}
				if err := proto.Unmarshal(data, blk); err != nil {
					require.NoError(b, err)
				}
			}
		})
		b.Run(fmt.Sprintf("protowire-zerocopy/payload=%dKiB", size/1024), func(b *testing.B) {
			b.SetBytes(int64(len(data)))
			b.ReportAllocs()
			for b.Loop() {
				blk := &pbbstream.Block{}
				if err := wireUnmarshal(data, blk); err != nil {
					require.NoError(b, err)
				}
			}
		})
	}
}
