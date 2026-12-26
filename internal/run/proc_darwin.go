package run

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// fionread is FIONREAD, _IOR('f', 127, int), which x/sys/unix leaves out.
const fionread = 0x4004667f

const zombie = 5 // SZOMB in sys/proc.h

// allIgnoreSIGINT reports whether the group has members and every one ignores SIGINT.
func allIgnoreSIGINT(pgid int) bool {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return false
	}
	found := false
	for _, p := range procs {
		if p.Proc.P_stat == zombie {
			continue
		}
		if p.Proc.P_sigignore&(1<<(syscall.SIGINT-1)) == 0 {
			return false
		}
		found = true
	}
	return found
}
