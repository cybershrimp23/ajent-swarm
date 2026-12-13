//go:build darwin

package fleet

import (
	"time"

	"golang.org/x/sys/unix"
)

func procStartSupported() bool { return true }

// procStart returns the process's start time as the kernel sees it, or false
// when no readable process answers at pid.
func procStart(pid int) (time.Time, bool) {
	if pid <= 0 {
		return time.Time{}, false
	}
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return time.Time{}, false
	}
	start := kp.Proc.P_starttime
	return time.Unix(start.Sec, int64(time.Duration(start.Usec)*time.Microsecond)), true
}
