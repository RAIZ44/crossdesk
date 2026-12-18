//go:build windows

package platform

import (
	"os"
	"syscall"
)

// IsTerminal reports whether f is attached to a Windows console.
func IsTerminal(f *os.File) bool {
	var mode uint32
	return syscall.GetConsoleMode(syscall.Handle(f.Fd()), &mode) == nil
}

// Main needs no process-main-thread event loop on Windows. OLE owns a
// separate, locked STA thread.
func Main(f func() error) error { return f() }
