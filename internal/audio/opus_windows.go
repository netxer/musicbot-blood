//go:build windows

package audio

import "fmt"

func newOpusEncoder() (FrameEncoder, error) {
	return nil, fmt.Errorf("CGO libopus encoder is only supported on Linux/Unix (run inside Docker)")
}
