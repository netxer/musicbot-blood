//go:build !windows && !linux

package audio

import "os"

func shrinkPipeBuffer(*os.File) {}
