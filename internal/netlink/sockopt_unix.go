//go:build unix

package netlink

import "syscall"

// setBroadcast enables SO_BROADCAST. BSD-derived stacks (macOS) reject
// sendto(255.255.255.255) and directed broadcasts with EACCES unless it is
// set. Go's runtime usually sets it on datagram sockets already; doing it
// explicitly keeps us independent of that implementation detail.
func setBroadcast(fd uintptr) error {
	return syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_BROADCAST, 1)
}
