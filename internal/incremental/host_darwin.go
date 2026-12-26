package incremental

import "golang.org/x/sys/unix"

// bootID changes at every restart: after a power cut, files written before it may be incomplete.
func bootID() string {
	id, _ := unix.Sysctl("kern.bootsessionuuid")
	return id
}
