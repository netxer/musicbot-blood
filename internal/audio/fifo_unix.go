//go:build !windows

package audio

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

func openFIFO(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create fifo parent dir: %w", err)
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("remove stale fifo: %w", err)
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		return nil, fmt.Errorf("mkfifo %q: %w", path, err)
	}

	// Open O_RDWR|O_NONBLOCK so go-librespot always sees an active reader and
	// Close() unblocks pending Read() calls via Go's netpoller.
	f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		_ = os.Remove(path)
		return nil, fmt.Errorf("open fifo %q: %w", path, err)
	}

	shrinkPipeBuffer(f)
	return f, nil
}
