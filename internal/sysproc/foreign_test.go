package sysproc

import (
	"os"
	"os/exec"
	"runtime"
	"testing"
	"time"
)

func TestForeignCwd(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	l := NewLinux("")
	if foreign, known := l.ForeignCwd(os.Getpid()); foreign || !known {
		t.Errorf("own process: foreign=%v known=%v", foreign, known)
	}
	if _, known := l.ForeignCwd(-1); known {
		t.Error("a missing process must be unknown")
	}

	// A directory that exists only inside a sandbox with its own root.
	const dir = "/agentctl-foreign-cwd-test"
	cmd := exec.Command("bwrap", "--die-with-parent", "--unshare-pid",
		"--ro-bind", "/usr", "/usr", "--symlink", "usr/bin", "/bin",
		"--symlink", "usr/lib", "/lib", "--symlink", "usr/lib64", "/lib64",
		"--tmpfs", dir, "--chdir", dir, "/bin/sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Skip("bwrap unavailable:", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	for i := 0; i < 100; i++ {
		procs, err := l.Scan()
		if err != nil {
			t.Fatal(err)
		}
		for pid, p := range procs {
			if p.Cwd != dir {
				continue
			}
			if foreign, known := l.ForeignCwd(pid); !foreign || !known {
				t.Errorf("sandboxed process: foreign=%v known=%v", foreign, known)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Skip("bwrap could not create a sandbox here")
}
