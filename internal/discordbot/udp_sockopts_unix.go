//go:build !windows

package discordbot

import (
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	voiceUDPSocketBufBytes = 512 * 1024
	voiceDSCPExpeditedFwd  = 0xB8 // EF DSCP (46 << 2) for real-time voice RTP
)

func voiceUDPSockControl(_ string, _ string, c syscall.RawConn) error {
	_ = c.Control(func(fd uintptr) {
		_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_SNDBUF, voiceUDPSocketBufBytes)
		_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF, voiceUDPSocketBufBytes)
		_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_TOS, voiceDSCPExpeditedFwd)
	})
	return nil
}
