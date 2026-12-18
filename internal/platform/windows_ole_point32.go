//go:build windows && 386

package platform

import "syscall"

// stdcall passes the by-value POINTL in two 32-bit stack words on 386.
// Splitting it here also gives NewCallback the correct stack cleanup size.
func winDropEnterCallback() uintptr {
	return syscall.NewCallback(func(this, data, keys, x, y, effect uintptr) uintptr {
		return winDropEnter(this, data, keys, effect)
	})
}

func winDropOverCallback() uintptr {
	return syscall.NewCallback(func(this, keys, x, y, effect uintptr) uintptr {
		return winDropOver(this, keys, effect)
	})
}

func winDropDropCallback() uintptr {
	return syscall.NewCallback(func(this, data, keys, x, y, effect uintptr) uintptr {
		return winDropDrop(this, data, keys, effect)
	})
}
