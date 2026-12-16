package benchmarks

import (
	"bytes"
	"fmt"
	"os"
	"testing"

	"github.com/klauspost/compress/s2"
	"github.com/klauspost/compress/zstd"
	"github.com/pierrec/lz4/v4"
)

func BenchmarkCompress(b *testing.B) {
	for _, f := range []string{"/tmp/solana_head.pb", "/tmp/base_head.pb"} {
		data, err := os.ReadFile(f)
		if err != nil {
			b.Logf("skipping %s: %s", f, err)
			continue
		}
		name := f[5:]
		for _, lvl := range []zstd.EncoderLevel{zstd.SpeedFastest, zstd.SpeedDefault} {
			enc, _ := zstd.NewWriter(nil, zstd.WithEncoderLevel(lvl), zstd.WithEncoderConcurrency(1))
			comp := enc.EncodeAll(data, nil)
			dec, _ := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
			b.Run(fmt.Sprintf("%s/zstd-%s/compress(ratio=%.1f)", name, lvl, float64(len(data))/float64(len(comp))), func(b *testing.B) {
				b.SetBytes(int64(len(data)))
				dst := make([]byte, 0, len(data))
				for b.Loop() {
					dst = enc.EncodeAll(data, dst[:0])
				}
			})
			b.Run(fmt.Sprintf("%s/zstd-%s/decompress", name, lvl), func(b *testing.B) {
				b.SetBytes(int64(len(data)))
				dst := make([]byte, 0, len(data))
				for b.Loop() {
					dst, _ = dec.DecodeAll(comp, dst[:0])
				}
			})
		}
		for _, c := range []struct {
			name   string
			encode func(dst, src []byte) []byte
		}{{"s2", s2.Encode}, {"s2-better", s2.EncodeBetter}} {
			encode := func(dst []byte) []byte { return c.encode(dst, data) }
			comp := encode(nil)
			b.Run(fmt.Sprintf("%s/%s/compress(ratio=%.1f)", name, c.name, float64(len(data))/float64(len(comp))), func(b *testing.B) {
				b.SetBytes(int64(len(data)))
				dst := make([]byte, s2.MaxEncodedLen(len(data)))
				for b.Loop() {
					encode(dst)
				}
			})
			b.Run(fmt.Sprintf("%s/%s/decompress", name, c.name), func(b *testing.B) {
				b.SetBytes(int64(len(data)))
				dst := make([]byte, len(data))
				for b.Loop() {
					_, _ = s2.Decode(dst, comp)
				}
			})
		}
		// lz4
		var buf bytes.Buffer
		w := lz4.NewWriter(&buf)
		w.Write(data)
		w.Close()
		b.Run(fmt.Sprintf("%s/lz4/compress(ratio=%.1f)", name, float64(len(data))/float64(buf.Len())), func(b *testing.B) {
			b.SetBytes(int64(len(data)))
			dst := make([]byte, lz4.CompressBlockBound(len(data)))
			var c lz4.Compressor
			for b.Loop() {
				c.CompressBlock(data, dst)
			}
		})
		src := make([]byte, lz4.CompressBlockBound(len(data)))
		var c lz4.Compressor
		n, _ := c.CompressBlock(data, src)
		b.Run(fmt.Sprintf("%s/lz4/decompress", name), func(b *testing.B) {
			b.SetBytes(int64(len(data)))
			dst := make([]byte, len(data))
			for b.Loop() {
				lz4.UncompressBlock(src[:n], dst)
			}
		})
	}
}
