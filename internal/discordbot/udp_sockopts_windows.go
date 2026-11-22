//go:build windows

package discordbot

import "syscall"

func voiceUDPSockControl(_ string, _ string, _ syscall.RawConn) error {
	return nil
}
