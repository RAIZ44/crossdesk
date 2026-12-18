//go:build unix

package xfer

import "syscall"

// os.Root confines symlink resolution; O_NONBLOCK also prevents a replaced
// FIFO from stalling open before the caller can verify the file's identity.
const nonblockFlag = syscall.O_NONBLOCK
