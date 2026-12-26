package xcode

import "syscall"

// background uses setpriority(PRIO_DARWIN_PROCESS), as taskpolicy(8) does. The band goes to every
// process that pid starts from then on.
func background(pid int, on bool) error {
	const prioDarwinProcess, prioDarwinBG = 4, 0x1000
	prio := 0
	if on {
		prio = prioDarwinBG
	}
	if err := syscall.Setpriority(prioDarwinProcess, pid, prio); err != syscall.ESRCH {
		return err
	}
	return nil // it has ended
}
