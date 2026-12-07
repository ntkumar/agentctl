package systemd

import (
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// DefaultCgroupRoot is where the unified hierarchy is normally mounted.
const DefaultCgroupRoot = "/sys/fs/cgroup"

// The readers below take the root of the unified hierarchy and a cgroup path
// relative to it, as found in /proc/<pid>/cgroup. All are best-effort: a cgroup
// that is gone, or a controller that is off, reads as nothing.

// dir returns the directory of a cgroup. Paths that lead outside the visible
// hierarchy, as seen from inside a cgroup namespace, are refused.
func dir(root, cgroup string) (string, bool) {
	if !strings.HasPrefix(cgroup, "/") || strings.Contains(cgroup+"/", "/../") {
		return "", false
	}
	return filepath.Join(root, cgroup), true
}

func read(root, cgroup, name string) string {
	d, ok := dir(root, cgroup)
	if !ok {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(d, name))
	if err != nil {
		return ""
	}
	return string(b)
}

// field returns the value of a "key value" line.
func field(content, key string) (uint64, bool) {
	for _, line := range strings.Split(content, "\n") {
		if k, v, ok := strings.Cut(line, " "); ok && k == key {
			n, err := strconv.ParseUint(v, 10, 64)
			return n, err == nil
		}
	}
	return 0, false
}

// Frozen reports whether the cgroup freezer has stopped the cgroup, whether it
// was frozen itself or through one of its ancestors.
func Frozen(root, cgroup string) bool {
	v, ok := field(read(root, cgroup, "cgroup.events"), "frozen")
	return ok && v == 1
}

// CPUUsec is the CPU time in microseconds used by everything that has ever run
// in the cgroup, including processes that have since exited.
func CPUUsec(root, cgroup string) (uint64, bool) {
	return field(read(root, cgroup, "cpu.stat"), "usage_usec")
}

// Memory is the memory charged to the cgroup in bytes. It includes file cache.
func Memory(root, cgroup string) uint64 {
	n, _ := strconv.ParseUint(strings.TrimSpace(read(root, cgroup, "memory.current")), 10, 64)
	return n
}

// Members lists the processes in the cgroup and all cgroups below it.
func Members(root, cgroup string) []int {
	d, ok := dir(root, cgroup)
	if !ok {
		return nil
	}
	var pids []int
	_ = filepath.WalkDir(d, func(path string, e fs.DirEntry, err error) error {
		if err != nil || !e.IsDir() {
			return nil // a sub-cgroup removed mid-walk is not a failure
		}
		b, err := os.ReadFile(filepath.Join(path, "cgroup.procs"))
		if err != nil {
			return nil
		}
		for _, f := range strings.Fields(string(b)) {
			if pid, err := strconv.Atoi(f); err == nil && pid > 0 {
				pids = append(pids, pid)
			}
		}
		return nil
	})
	return pids
}

// SelfFrozen reports whether the cgroup was asked to freeze itself. A cgroup
// that is Frozen without this was frozen through an ancestor, and thawing it
// alone does nothing.
func SelfFrozen(root, cgroup string) bool {
	return strings.TrimSpace(read(root, cgroup, "cgroup.freeze")) == "1"
}
