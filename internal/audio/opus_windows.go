//go:build windows

package audio

import "fmt"

func newOpusEncoder() (opusEncoder, error) {
	return nil, fmt.Errorf("CGO libopus encoder is only supported on Linux/Unix (run inside Docker)")
}
