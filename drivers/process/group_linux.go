package process

import (
	"bytes"
	"os"
	"strconv"
)

// P_PID from <linux/wait.h>.
const pPID = 1

// othersAlive reports whether a live member of the group exists besides the
// zombie leader (pid == pgid). On Linux kill(-pgid, 0) also succeeds for a
// group made only of zombies, so the members are listed from /proc instead.
func othersAlive(pgid int) (bool, error) {
	d, err := os.Open("/proc")
	if err != nil {
		return false, err
	}
	names, err := d.Readdirnames(-1)
	d.Close()
	if err != nil {
		return false, err
	}
	for _, name := range names {
		pid, err := strconv.Atoi(name)
		if err != nil || pid == pgid {
			continue
		}
		b, err := os.ReadFile("/proc/" + name + "/stat")
		if err != nil {
			continue // exited meanwhile
		}
		// "pid (comm) state ppid pgrp ...": comm may contain spaces and
		// parentheses, so parse after the last ')'.
		i := bytes.LastIndexByte(b, ')')
		if i < 0 {
			continue
		}
		f := bytes.Fields(b[i+1:])
		if len(f) < 3 {
			continue
		}
		if s := string(f[0]); s == "Z" || s == "X" || s == "x" {
			continue // zombies only wait for their reaper
		}
		if pg, err := strconv.Atoi(string(f[2])); err == nil && pg == pgid {
			return true, nil
		}
	}
	return false, nil
}
