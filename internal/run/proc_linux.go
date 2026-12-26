package run

import (
	"os"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const fionread = unix.TIOCINQ

// allIgnoreSIGINT reports whether the group has members and every one ignores SIGINT.
func allIgnoreSIGINT(pgid int) bool {
	procs, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	found := false
	for _, p := range procs {
		pid, err := strconv.Atoi(p.Name())
		if err != nil {
			continue
		}
		if g, err := syscall.Getpgid(pid); err != nil || g != pgid {
			continue
		}
		b, err := os.ReadFile("/proc/" + p.Name() + "/status")
		if err != nil {
			continue // it just ended
		}
		_, state, _ := strings.Cut(string(b), "\nState:\t")
		if strings.HasPrefix(state, "Z") {
			continue
		}
		_, mask, _ := strings.Cut(string(b), "\nSigIgn:\t")
		mask, _, _ = strings.Cut(mask, "\n")
		ignored, err := strconv.ParseUint(mask, 16, 64)
		if err != nil || ignored&(1<<(syscall.SIGINT-1)) == 0 {
			return false
		}
		found = true
	}
	return found
}
