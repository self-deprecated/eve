//go:build unix

package incremental

import (
	"io/fs"
	"syscall"
)

func hardLinks(fi fs.FileInfo) int {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && fi.Mode().IsRegular() {
		return int(st.Nlink)
	}
	return 1
}
