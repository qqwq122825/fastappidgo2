//go:build darwin

package hostlimits

import (
	"encoding/binary"
	"syscall"
)

// Sysctl numeric values are native-endian binary, not decimal text. Most of
// these keys are uint32; retain a uint64 fallback for newer kernels. Sysctl
// strips one trailing NUL, so pad that byte back before decoding.
func sysctlNumber(name string) uint64 {
	if value, err := syscall.SysctlUint32(name); err == nil {
		return uint64(value)
	}
	value, err := syscall.Sysctl(name)
	if err != nil || len(value) == 0 || len(value) > 8 {
		return 0
	}
	var bytes [8]byte
	copy(bytes[:], value)
	if len(value) <= 4 {
		return uint64(binary.NativeEndian.Uint32(bytes[:4]))
	}
	return binary.NativeEndian.Uint64(bytes[:])
}

func kernelLimits() (uint64, uint64, uint64) {
	return sysctlNumber("kern.maxfilesperproc"), sysctlNumber("kern.maxfiles"), sysctlNumber("kern.num_files")
}
