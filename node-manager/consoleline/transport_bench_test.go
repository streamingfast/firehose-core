package consoleline

import (
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Transport benchmarks: a writer goroutine pushes one big line per iteration into a
// transport, the reader side copies it with io.Copy (32 KiB, like os/exec) or a bigger
// buffer. The reader discards (no splitter) so we measure the transport only.

func benchTransport(b *testing.B, size int, newPair func(b *testing.B) (io.WriteCloser, io.Reader), readBuf int) {
	payload := make([]byte, size)
	w, r := newPair(b)

	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, readBuf)
		for {
			if _, err := io.CopyBuffer(io.Discard, struct{ io.Reader }{r}, buf); err != nil {
				return
			}
			return
		}
	}()

	b.SetBytes(int64(size))
	for b.Loop() {
		if _, err := w.Write(payload); err != nil {
			require.NoError(b, err)
		}
	}
	w.Close()
	<-done
}

func osPipe(b *testing.B) (io.WriteCloser, io.Reader) {
	r, w, err := os.Pipe()
	if err != nil {
		require.NoError(b, err)
	}
	return w, r
}

func unixSocket(b *testing.B) (io.WriteCloser, io.Reader) {
	path := filepath.Join(os.TempDir(), fmt.Sprintf("fb%d.sock", os.Getpid()))
	os.Remove(path)
	l, err := net.Listen("unix", path)
	if err != nil {
		require.NoError(b, err)
	}
	defer l.Close()
	ch := make(chan net.Conn, 1)
	go func() { c, _ := l.Accept(); ch <- c }()
	w, err := net.Dial("unix", path)
	if err != nil {
		require.NoError(b, err)
	}
	return w, <-ch
}

func tcpLoopback(b *testing.B) (io.WriteCloser, io.Reader) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		require.NoError(b, err)
	}
	defer l.Close()
	ch := make(chan net.Conn, 1)
	go func() { c, _ := l.Accept(); ch <- c }()
	w, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		require.NoError(b, err)
	}
	return w, <-ch
}

func BenchmarkTransport(b *testing.B) {
	sizes := []int{1 << 20, 10 << 20, 100 << 20}
	for _, size := range sizes {
		for _, tc := range []struct {
			name    string
			pair    func(*testing.B) (io.WriteCloser, io.Reader)
			readBuf int
		}{
			{"pipe/read32K", osPipe, 32 << 10},
			{"pipe/read1M", osPipe, 1 << 20},
			{"unix/read32K", unixSocket, 32 << 10},
			{"unix/read1M", unixSocket, 1 << 20},
			{"tcp/read32K", tcpLoopback, 32 << 10},
		} {
			b.Run(fmt.Sprintf("%s/size=%dMiB", tc.name, size>>20), func(b *testing.B) {
				benchTransport(b, size, tc.pair, tc.readBuf)
			})
		}
	}
}
