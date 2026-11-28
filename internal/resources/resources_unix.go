//go:build darwin || linux

package resources

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func readUsage() (time.Duration, uint64, bool) {
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		return 0, 0, false
	}
	cpu := time.Duration(usage.Utime.Sec)*time.Second + time.Duration(usage.Utime.Usec)*time.Microsecond +
		time.Duration(usage.Stime.Sec)*time.Second + time.Duration(usage.Stime.Usec)*time.Microsecond
	var peak uint64
	if usage.Maxrss > 0 {
		peak = uint64(usage.Maxrss)
		// getrusage reports bytes on macOS, kibibytes on Linux.
		if runtime.GOOS == "linux" {
			peak *= 1024
		}
	}
	return cpu, peak, true
}

func currentRSS() uint64 {
	if runtime.GOOS != "linux" {
		return 0
	}
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return 0
	}
	resident, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return 0
	}
	return resident * uint64(os.Getpagesize())
}

func openFDs() int {
	path := "/dev/fd"
	if runtime.GOOS == "linux" {
		path = "/proc/self/fd"
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return -1
	}
	// The directory enumeration itself briefly opens one descriptor. It is
	// already closed when ReadDir returns, so do not count that observer FD.
	return max(len(entries)-1, 0)
}
