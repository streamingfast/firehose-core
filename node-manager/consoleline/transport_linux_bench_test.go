//go:build linux

package consoleline

import (
	"fmt"
	"io"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

const fSetPipeSz = 1031 // F_SETPIPE_SZ

func bigPipe(size int) func(b *testing.B) (io.WriteCloser, io.Reader) {
	return func(b *testing.B) (io.WriteCloser, io.Reader) {
		r, w, err := os.Pipe()
		if err != nil {
			require.NoError(b, err)
		}
		if _, _, e := syscall.Syscall(syscall.SYS_FCNTL, w.Fd(), fSetPipeSz, uintptr(size)); e != 0 {
			require.NoError(b, e, "F_SETPIPE_SZ")
		}
		return w, r
	}
}

func BenchmarkTransportBigPipe(b *testing.B) {
	for _, size := range []int{10 << 20, 100 << 20} {
		for _, pipeSz := range []int{1 << 20} {
			b.Run(fmt.Sprintf("pipe%dMiB/read1M/size=%dMiB", pipeSz>>20, size>>20), func(b *testing.B) {
				benchTransport(b, size, bigPipe(pipeSz), 1<<20)
			})
		}
	}
}
