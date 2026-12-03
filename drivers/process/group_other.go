//go:build unix && !darwin && !linux

package process

import "syscall"

// waitExitedNoReap is not implemented here: waitLoop reaps right away and
// leftover group members are not cleaned up after a natural exit.
func waitExitedNoReap(int) error { return syscall.ENOSYS }

func othersAlive(int) (bool, error) { return false, nil }

func leaderReaped(int) bool { return false }
