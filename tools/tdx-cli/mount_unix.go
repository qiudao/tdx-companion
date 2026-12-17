//go:build !windows

package main

import (
	"bytes"
	"os/exec"
	"syscall"
)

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

func decodeGB18030(b []byte) (string, error) {
	if len(b) == 0 {
		return "", nil
	}
	cmd := exec.Command("iconv", "-c", "-f", "GB18030", "-t", "UTF-8")
	cmd.Stdin = bytes.NewReader(b)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}
