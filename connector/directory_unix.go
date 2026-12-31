//go:build !windows

package connector

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// A FIFO substituted after Lstat must not wait for a reader during open.
const rangeOpenFlags = unix.O_NONBLOCK

func pathIsAbsolute(value string) bool { return filepath.IsAbs(value) }

func openLocalRoot(value string) (*os.Root, error) { return os.OpenRoot(value) }
