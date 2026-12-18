//go:build !unix && !windows

package netlink

// setBroadcast is a no-op where the socket option is not exposed (js,
// wasip1, plan9). Discovery is best effort there; Peer still works.
func setBroadcast(fd uintptr) error { return nil }
