//go:build unix

package procfs

import (
	"os"
	"syscall"
)

// dirOwner returns the uid owning dir (for /proc/<pid>, the process's uid).
func dirOwner(dir string) uint32 {
	if fi, err := os.Stat(dir); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			return st.Uid
		}
	}
	return 0
}
