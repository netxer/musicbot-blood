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

var voiceUDPDiscoveryOnlyFilter = []unix.SockFilter{
	{Code: 0x28, Jt: 0, Jf: 0, K: 8},      // ldh [8]: load first uint16 of UDP payload (after 8-byte UDP header)
	{Code: 0x15, Jt: 0, Jf: 1, K: 0x0002}, // jeq #0x0002: Discord IP discovery response type == 2
	{Code: 0x06, Jt: 0, Jf: 0, K: 0xffff}, // ret #0xffff: accept IP discovery packet
	{Code: 0x06, Jt: 0, Jf: 0, K: 0},      // ret #0: discard incoming RTP/RTCP packets in kernel before rx_queue
}

func voiceUDPSockControl(_ string, _ string, c syscall.RawConn) error {
	_ = c.Control(func(fd uintptr) {
		_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_SNDBUF, voiceUDPSocketBufBytes)
		_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF, voiceUDPSocketBufBytes)
		_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_TOS, voiceDSCPExpeditedFwd)
		fprog := unix.SockFprog{
			Len:    uint16(len(voiceUDPDiscoveryOnlyFilter)),
			Filter: &voiceUDPDiscoveryOnlyFilter[0],
		}
		_ = unix.SetsockoptSockFprog(int(fd), unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &fprog)
	})
	return nil
}
