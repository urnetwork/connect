package lagdriftsim

import (
	"syscall"
	"time"
)

// The process's CPU time so far, user and system.
func processCpu() time.Duration {
	process, err := syscall.GetCurrentProcess()
	if err != nil {
		return 0
	}
	var creationTime, exitTime, kernelTime, userTime syscall.Filetime
	if err := syscall.GetProcessTimes(process, &creationTime, &exitTime, &kernelTime, &userTime); err != nil {
		return 0
	}
	return filetimeDuration(kernelTime) + filetimeDuration(userTime)
}

// A Filetime that holds a length of time, in units of 100 ns. Its Nanoseconds
// is for a point in time, and counts from 1970.
func filetimeDuration(t syscall.Filetime) time.Duration {
	return time.Duration(int64(t.HighDateTime)<<32|int64(t.LowDateTime)) * 100
}
