//go:build !darwin

package incremental

import (
	"os"
	"strings"
)

// bootID changes at every restart; "" where there is no way to tell.
func bootID() string {
	b, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(b))
}
