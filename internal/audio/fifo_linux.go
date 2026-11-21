//go:build linux

package audio

import (
	"os"

	"golang.org/x/sys/unix"
)

func shrinkPipeBuffer(f *os.File) {
	// Best-effort: shrink kernel FIFO buffer to 8 KiB (~46ms at 44.1kHz stereo s16le)
	// so pause/seek latency stays low.
	_, _ = unix.FcntlInt(f.Fd(), unix.F_SETPIPE_SZ, 8192)
}
