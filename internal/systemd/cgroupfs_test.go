package systemd

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func put(t *testing.T, root, name, content string) {
	t.Helper()
	p := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCgroupReaders(t *testing.T) {
	root := filepath.Join(t.TempDir(), "cg")
	put(t, root, "a.service/cgroup.events", "populated 1\nfrozen 1\n")
	put(t, root, "a.service/cpu.stat", "usage_usec 1500\nuser_usec 1000\n")
	put(t, root, "a.service/memory.current", "4096\n")
	put(t, root, "a.service/cgroup.procs", "10\n11\n")
	put(t, root, "a.service/sub/cgroup.procs", "12\n0\n")
	put(t, root, "b.service/cgroup.events", "populated 1\nfrozen 0\n")
	put(t, root, "../outside/cgroup.events", "frozen 1\n")

	if !Frozen(root, "/a.service") || Frozen(root, "/b.service") || Frozen(root, "/gone.service") {
		t.Error("Frozen")
	}
	if v, ok := CPUUsec(root, "/a.service"); !ok || v != 1500 {
		t.Errorf("CPUUsec = %d, %v", v, ok)
	}
	if _, ok := CPUUsec(root, "/b.service"); ok {
		t.Error("CPUUsec without cpu.stat")
	}
	if v := Memory(root, "/a.service"); v != 4096 {
		t.Errorf("Memory = %d", v)
	}
	got := Members(root, "/a.service")
	slices.Sort(got)
	if !slices.Equal(got, []int{10, 11, 12}) {
		t.Errorf("Members = %v", got)
	}
	for _, bad := range []string{"", "a.service", "/../outside", "/a.service/.."} {
		if _, ok := dir(root, bad); ok {
			t.Errorf("dir accepted %q", bad)
		}
	}
}
