//go:build windows

package main

func isMountPoint(path, parent string) bool {
	return false
}
