//go:build !linux

package firecore

import "os"

func setPipeSize(*os.File) {}
