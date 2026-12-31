//go:build !windows

package connector

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestDirectoryRangeOpenRejectsSubstitutedFIFO(t *testing.T) {
	root := t.TempDir()
	d := LocalDirectory(root)
	defer d.Close()
	if err := d.initialize(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "file")
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	// Exercise the open after the preflight check, first without a reader,
	// then with a reader so open succeeds and descriptor validation is required.
	for _, withReader := range []bool{false, true} {
		if withReader {
			reader, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
		}
		done := make(chan error, 1)
		go func() {
			file, _, err := d.openRangeFile("file", os.O_WRONLY|os.O_APPEND)
			if file != nil {
				_ = file.Close()
			}
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Fatalf("accepted FIFO with reader = %t", withReader)
			}
		case <-time.After(2 * time.Second):
			if reader, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0); err == nil {
				_ = reader.Close()
			}
			t.Fatal("opening FIFO blocked")
		}
	}
}
