//go:build windows && (amd64 || arm64)

package platform

import "syscall"

// POINTL is two LONGs, passed by value in one 8-byte integer register on
// Windows amd64 and arm64. Do not declare it as a pointer or two arguments.
func winDropEnterCallback() uintptr {
	return syscall.NewCallback(func(this, data, keys, point, effect uintptr) uintptr {
		return winDropEnter(this, data, keys, effect)
	})
}

func winDropOverCallback() uintptr {
	return syscall.NewCallback(func(this, keys, point, effect uintptr) uintptr {
		return winDropOver(this, keys, effect)
	})
}

func winDropDropCallback() uintptr {
	return syscall.NewCallback(func(this, data, keys, point, effect uintptr) uintptr {
		return winDropDrop(this, data, keys, effect)
	})
}
