//go:build !linux && !darwin

package fleet

import "time"

// procStartSupported reports whether the platform can read a process's start
// time, the proof that a pid still names the process it was recorded as.
func procStartSupported() bool { return false }

// procStart never resolves here, so identity checks fall back to liveness.
func procStart(pid int) (time.Time, bool) { return time.Time{}, false }
