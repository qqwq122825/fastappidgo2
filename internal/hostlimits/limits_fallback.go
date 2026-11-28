//go:build !darwin && !linux

package hostlimits

func processLimits() (uint64, uint64, bool)  { return 0, 0, false }
func kernelLimits() (uint64, uint64, uint64) { return 0, 0, 0 }
