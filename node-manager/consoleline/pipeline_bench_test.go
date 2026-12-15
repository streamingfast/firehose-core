package consoleline

import (
	"fmt"
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// BenchmarkPipeToSplitter: end to end of the reader's first stage. A writer goroutine
// writes a whole "FIRE BLOCK" line into an OS pipe (like the node's write(2)), the reader
// side is io.Copy(splitter, pipe), exactly what os/exec does with StdoutWriter.
func BenchmarkPipeToSplitter(b *testing.B) {
	for _, size := range []int{2300 * 1024, 16 << 20, 100 << 20} {
		line := benchBlockLine(size)
		b.Run(fmt.Sprintf("payload=%dKiB", size/1024), func(b *testing.B) {
			r, w, err := os.Pipe()
			if err != nil {
				require.NoError(b, err)
			}
			var blocks int
			splitter := NewSplitter(0, func(string) {}, func(*Block) { blocks++ })
			splitter.Write([]byte("FIRE INIT 3.0 sf.ethereum.type.v2.Block\n"))

			done := make(chan struct{})
			go func() { defer close(done); io.Copy(splitter, r) }()

			b.SetBytes(int64(len(line)))
			for b.Loop() {
				if _, err := w.Write(line); err != nil {
					require.NoError(b, err)
				}
			}
			w.Close()
			<-done
			require.Equal(b, b.N, blocks)
		})
	}
}
