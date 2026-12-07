//go:build linux

package procfs

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseStatCommWithParens(t *testing.T) {
	line := "4242 (my (weird) prog) S 1 4242 4242 34816 4242 4194560 1 0 0 0 150 50 0 0 20 0 7 0 98765 1000 200 18446744073709551615\n"
	p, err := ParseStat([]byte(line))
	if err != nil {
		t.Fatal(err)
	}
	if p.PID != 4242 || p.Comm != "my (weird) prog" || p.State != 'S' || p.PPID != 1 {
		t.Fatalf("bad parse: %+v", p)
	}
	if p.UTime != 150 || p.STime != 50 || p.Threads != 7 || p.StartTicks != 98765 || p.TTYNr != 34816 {
		t.Fatalf("bad numeric fields: %+v", p)
	}
}

func TestParseStatMalformed(t *testing.T) {
	for _, s := range []string{"", "12 noparens", "12 (x) S 1 2"} {
		if _, err := ParseStat([]byte(s)); err == nil {
			t.Errorf("expected error for %q", s)
		}
	}
}

func TestTTYName(t *testing.T) {
	cases := map[int]string{0: "", 34816: "/dev/pts/0", 34819: "/dev/pts/3", 1025: "/dev/tty1"}
	for nr, want := range cases {
		if got := TTYName(nr); got != want {
			t.Errorf("TTYName(%d)=%q want %q", nr, got, want)
		}
	}
}

func TestReadSelf(t *testing.T) {
	p, err := Read("/proc", os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if p.PID != os.Getpid() || len(p.Cmdline) == 0 || p.RSSBytes == 0 || p.Cwd == "" {
		t.Fatalf("incomplete self read: %+v", p)
	}
	st, err := StartTicksOf("/proc", os.Getpid())
	if err != nil || st != p.StartTicks {
		t.Fatalf("StartTicksOf=%d,%v want %d", st, err, p.StartTicks)
	}
	if _, err := BootTime("/proc"); err != nil {
		t.Fatal(err)
	}
}

func TestSocketInodes(t *testing.T) {
	fds := []FD{{0, "/dev/null"}, {3, "socket:[123]"}, {4, "pipe:[9]"}, {5, "socket:[456]"}, {6, "socket:[x]"}}
	if n := NonStdTargets(fds); len(n) != 4 || n[0] != "socket:[123]" {
		t.Fatalf("NonStdTargets %v", n)
	}
	got := SocketInodes(fds)
	if len(got) != 2 || got[0] != 123 || got[1] != 456 {
		t.Fatalf("got %v", got)
	}
}

func TestCgroup(t *testing.T) {
	root := t.TempDir()
	for pid, content := range map[string]string{
		"1": "0::/system.slice/a.service\n",
		"2": "4:memory:/legacy\n1:name=systemd:/x\n0::/user.slice/b.scope\n", // hybrid
		"3": "4:memory:/legacy\n",                                            // cgroup v1 only
	} {
		if err := os.MkdirAll(filepath.Join(root, pid), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, pid, "cgroup"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for pid, want := range map[int]string{1: "/system.slice/a.service", 2: "/user.slice/b.scope", 3: "", 4: ""} {
		if got := Cgroup(root, pid); got != want {
			t.Errorf("Cgroup(%d) = %q, want %q", pid, got, want)
		}
	}
}
