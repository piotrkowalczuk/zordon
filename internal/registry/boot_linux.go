//go:build linux

package registry

import (
	"strconv"
	"strings"

	"github.com/piotrkowalczuk/zordon/internal/zfs"
)

func currentBootID() string {
	b, err := zfs.Read("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func processStartID(pid int) string {
	if pid <= 1 {
		return ""
	}
	b, err := zfs.Read("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return ""
	}
	return parseLinuxProcStart(string(b))
}
