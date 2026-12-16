//go:build linux

package benchmarks

import (
	"os"
	"strconv"
	"syscall"
)

// setPipeSize applies BENCH_PIPE_SIZE (bytes) to the write end with F_SETPIPE_SZ.
func setPipeSize(w *os.File) {
	v := os.Getenv("BENCH_PIPE_SIZE")
	if v == "" {
		return
	}
	size, _ := strconv.Atoi(v)
	rc, err := w.SyscallConn()
	if err != nil {
		panic(err)
	}
	rc.Control(func(fd uintptr) {
		if _, _, e := syscall.Syscall(syscall.SYS_FCNTL, fd, 1031, uintptr(size)); e != 0 {
			panic(e)
		}
	})
}
