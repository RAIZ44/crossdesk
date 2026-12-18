//go:build !darwin && !windows

package platform

import "os"

// IsTerminal is unavailable on unsupported platforms.
func IsTerminal(f *os.File) bool { return false }

// New returns the platform implementation for this OS.
func New() (Platform, error) { return nil, ErrUnsupported }

// Main runs f.
func Main(f func() error) error { return f() }
