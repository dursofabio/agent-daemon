//go:build darwin || linux

package process

import (
	"syscall"
	"unsafe"
)

// waitExitedNoReap blocks until the process pid has exited, without reaping
// it: the zombie keeps its pid, and with it the process group id, reserved
// until cmd.Wait collects it.
func waitExitedNoReap(pid int) error {
	// siginfo_t is 128 bytes on Linux and 104 on macOS; 16 words cover both
	// with the alignment the kernel expects.
	var info [16]uint64
	for {
		_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, pPID, uintptr(pid),
			uintptr(unsafe.Pointer(&info)), syscall.WEXITED|syscall.WNOWAIT, 0, 0)
		switch errno {
		case 0:
			return nil
		case syscall.EINTR:
			continue
		default:
			return errno
		}
	}
}

// leaderReaped reports whether pid, a child of ours, has already been reaped
// (waitid fails with ECHILD). Used by tests to check that the group is never
// signalled after the reap.
func leaderReaped(pid int) bool {
	var info [16]uint64
	for {
		_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, pPID, uintptr(pid),
			uintptr(unsafe.Pointer(&info)), syscall.WEXITED|syscall.WNOWAIT|syscall.WNOHANG, 0, 0)
		if errno == syscall.EINTR {
			continue
		}
		return errno == syscall.ECHILD
	}
}
