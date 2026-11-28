//go:build !darwin && !linux

package resources

import "time"

// Unsupported operating systems still expose Go heap/goroutine information.
func readUsage() (time.Duration, uint64, bool) { return 0, 0, false }
func currentRSS() uint64                       { return 0 }
func openFDs() int                             { return -1 }
