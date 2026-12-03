package process

import (
	"errors"
	"syscall"
)

// P_PID from <sys/wait.h> (idtype_t: P_ALL, P_PID, P_PGID).
const pPID = 1

// othersAlive reports whether a live member of the group exists besides the
// zombie leader. On macOS kill(-pgid, 0) returns EPERM when every member is
// a zombie, success as soon as one live member can be signalled, ESRCH when
// the group is empty. A live member we may not signal also yields EPERM: it
// could not be stopped anyway.
func othersAlive(pgid int) (bool, error) {
	err := killFn(-pgid, 0)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, syscall.EPERM), errors.Is(err, syscall.ESRCH):
		return false, nil
	default:
		return false, err
	}
}
