//go:build !windows

package main

import "syscall"

func isMountPoint(path, parent string) bool {
	var st1, st2 syscall.Stat_t
	if err := syscall.Stat(path, &st1); err != nil {
		return false
	}
	if err := syscall.Stat(parent, &st2); err != nil {
		return false
	}
	return st1.Dev != st2.Dev
}
