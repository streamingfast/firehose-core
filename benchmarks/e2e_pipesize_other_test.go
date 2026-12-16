//go:build !linux

package benchmarks

import "os"

func setPipeSize(*os.File) {}
