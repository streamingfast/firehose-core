package firecore

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/streamingfast/firehose-core/internal/utils"
	"github.com/streamingfast/firehose-core/node-manager/consoleline"
	nmmetrics "github.com/streamingfast/firehose-core/node-manager/metrics"
	"go.uber.org/zap"
)

// BenchmarkReadBlock measures ConsoleReader.ReadBlock for an already decoded block line
// (what the splitter hands over) plus the ClampLibNum call done right after by the plugin.
// The payload is opaque to the reader, so its content does not matter.
func BenchmarkReadBlock(b *testing.B) {
	for _, size := range []int{2300 * 1024, 16 << 20, 100 << 20} {
		payload := make([]byte, size)
		rand.New(rand.NewSource(1)).Read(payload)

		b.Run(fmt.Sprintf("payload=%dKiB", size/1024), func(b *testing.B) {
			lines := make(chan consoleline.Line, 1)
			reader := newConsoleReader(nil, zlogTest, tracerTest)
			reader.ReadLines(lines)
			if err := reader.readInit("3.0 sf.ethereum.type.v2.Block geth 1.0"); err != nil {
				require.NoError(b, err)
			}
			line := consoleline.Line{Block: &consoleline.Block{
				Header:  "21000000 0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa 20999999 0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb 20999900 1700000000000000000",
				Payload: payload,
			}}

			for b.Loop() {
				lines <- line
				blk, err := reader.ReadBlock()
				if err != nil {
					require.NoError(b, err)
				}
				utils.ClampLibNum(blk, zap.NewNop(), nmmetrics.InvalidLibNumClampedCount)
			}
		})
	}
}
