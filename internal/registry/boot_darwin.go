//go:build darwin

package registry

import (
	"strings"
	"syscall"
)

func currentBootID() string {
	v, err := syscall.Sysctl("kern.bootsessionuuid")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(v)
}

func processStartID(int) string {
	return ""
}
