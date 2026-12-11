//go:build !windows

package sourcebundle

import "os"

func fileBarrier(file *os.File) error { return file.Sync() }
