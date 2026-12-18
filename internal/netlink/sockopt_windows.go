//go:build windows

package netlink

import "syscall"

// setBroadcast enables SO_BROADCAST. Winsock fails sendto to a broadcast
// address with WSAEACCES unless the socket has it set.
func setBroadcast(fd uintptr) error {
	return syscall.SetsockoptInt(syscall.Handle(fd), syscall.SOL_SOCKET, syscall.SO_BROADCAST, 1)
}
