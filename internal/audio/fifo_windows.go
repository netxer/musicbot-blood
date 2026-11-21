//go:build windows

package audio

import (
	"fmt"
	"os"
)

func openFIFO(path string) (*os.File, error) {
	return nil, fmt.Errorf("FIFO audio pipeline (%q) is only supported on Linux/Unix (run inside Docker)", path)
}
