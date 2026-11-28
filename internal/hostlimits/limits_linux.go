//go:build linux

package hostlimits

import (
	"os"
	"strconv"
	"strings"
)

func procNumber(path string) uint64 {
	bytes, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	value, err := strconv.ParseUint(strings.TrimSpace(string(bytes)), 10, 64)
	if err != nil {
		return 0
	}
	return value
}
func kernelLimits() (uint64, uint64, uint64) {
	perProcess := procNumber("/proc/sys/fs/nr_open")
	systemMax := procNumber("/proc/sys/fs/file-max")
	var open uint64
	// file-nr reports allocated, unused, maximum file handles. Allocated-unused
	// is the in-use system file-handle count, not this process's descriptor count.
	if data, err := os.ReadFile("/proc/sys/fs/file-nr"); err == nil {
		fields := strings.Fields(string(data))
		if len(fields) >= 2 {
			allocated, e1 := strconv.ParseUint(fields[0], 10, 64)
			unused, e2 := strconv.ParseUint(fields[1], 10, 64)
			if e1 == nil && e2 == nil && allocated >= unused {
				open = allocated - unused
			}
		}
	}
	return perProcess, systemMax, open
}
