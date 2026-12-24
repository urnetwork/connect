//go:build unix

package lagdriftsim

import (
	"syscall"
	"time"
)

// The process's CPU time so far, user and system.
func processCpu() time.Duration {
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		return 0
	}
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}
