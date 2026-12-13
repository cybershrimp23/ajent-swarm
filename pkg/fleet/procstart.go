package fleet

import "time"

// procStartSlack bounds how far the kernel's process start time may sit from a
// record's spawn stamp: boot time carries whole seconds and the store truncates
// the stamp the same way, so seconds of slack never read a reused pid as the
// process it replaced.
const procStartSlack = 5 * time.Second

// stillOurs reports whether the pid still names the process a record was
// spawned as, proved by the kernel's start time against the record's spawn
// stamp. A dead or reused pid answers false, so no signal or seat claim can
// reach whatever inherited it. Platforms without process start times fall
// back to signal-0 liveness.
func stillOurs(pid int, startedAt time.Time) bool {
	if pid <= 0 {
		return false
	}
	if !procStartSupported() {
		return !pidGone(pid)
	}
	start, ok := procStart(pid)
	if !ok {
		return false
	}
	d := start.Sub(startedAt)
	return -procStartSlack <= d && d <= procStartSlack
}
