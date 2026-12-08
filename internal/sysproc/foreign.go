package sysproc

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// ForeignCwd reports whether a process's working directory path names a
// different directory, or none, in the daemon's filesystem, as it does for a
// process in a container. known is false when that cannot be determined.
func (l *Linux) ForeignCwd(pid int) (foreign, known bool) {
	link := filepath.Join(l.Root, strconv.Itoa(pid), "cwd")
	path, err := os.Readlink(link)
	if err != nil || strings.HasSuffix(path, " (deleted)") {
		return false, false
	}
	// Following the link reaches the process's own directory, wherever it is.
	theirs, err := os.Stat(link)
	if err != nil {
		return false, false
	}
	ours, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return true, true
	}
	if err != nil {
		return false, false
	}
	return !os.SameFile(theirs, ours), true
}
