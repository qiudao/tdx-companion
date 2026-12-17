//go:build windows

package main

import (
	"syscall"
	"unicode/utf16"
	"unsafe"
)

func isMountPoint(path, parent string) bool {
	return false
}

var (
	kernel32DLL             = syscall.NewLazyDLL("kernel32.dll")
	procMultiByteToWideChar = kernel32DLL.NewProc("MultiByteToWideChar")
)

func decodeGB18030(b []byte) (string, error) {
	if len(b) == 0 {
		return "", nil
	}
	for _, cp := range []uintptr{54936, 936} {
		n, _, _ := procMultiByteToWideChar.Call(cp, 0, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), 0, 0)
		if n > 0 {
			buf := make([]uint16, n)
			n2, _, _ := procMultiByteToWideChar.Call(cp, 0, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), uintptr(unsafe.Pointer(&buf[0])), n)
			if n2 > 0 {
				return string(utf16.Decode(buf[:n2])), nil
			}
		}
	}
	return string(b), nil
}
