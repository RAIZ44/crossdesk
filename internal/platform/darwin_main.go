//go:build darwin

package platform

/*
#include <unistd.h>
#include "darwin_share.h"
*/
import "C"

import (
	"errors"
	"os"
	"runtime"
	"sync/atomic"
)

// IsTerminal distinguishes a terminal from pipes, files and /dev/null.
func IsTerminal(f *os.File) bool { return C.isatty(C.int(f.Fd())) == 1 }

func init() {
	// Package initialization runs on the process main thread. AppKit must
	// keep that thread even though the application logic runs elsewhere.
	runtime.LockOSThread()
}

var darwinMainStarted atomic.Bool

// Main runs the AppKit event loop on the process main thread and f on a
// worker goroutine. Call it directly from main, before using AppKit services.
func Main(f func() error) error {
	if f == nil {
		return errors.New("platform: nil Main function")
	}
	if C.ms_app_is_main_thread() == 0 {
		return errors.New("platform: Main must be called on the process main thread")
	}
	if !darwinMainStarted.CompareAndSwap(false, true) {
		return errors.New("platform: Main may only run once")
	}
	if rc := C.ms_app_prepare(); rc != 0 {
		if rc == -3 {
			return errors.New("platform: macOS refused NSApplication accessory activation policy (WindowServer access is required)")
		}
		return errors.New("platform: could not initialize NSApplication")
	}
	done := make(chan error, 1)
	go func() {
		done <- f()
		C.ms_app_stop()
	}()
	if C.ms_app_run() != 0 {
		return errors.New("platform: NSApplication event loop failed")
	}
	select {
	case err := <-done:
		return err
	default:
		return errors.New("platform: NSApplication stopped before Main function returned")
	}
}
