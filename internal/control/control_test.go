//go:build linux

package control

import (
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ntkumar/agentctl/internal/procfs"
	"github.com/ntkumar/agentctl/internal/sysproc"
)

func TestSignalTreeLeavesExcludedSubtrees(t *testing.T) {
	cmd := exec.Command("sh", "-c", "sleep 61 & sleep 62 & wait")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	src := sysproc.NewLinux("/proc")
	var kept, other int
	for end := time.Now().Add(5 * time.Second); (kept == 0 || other == 0) && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		procs, err := src.Scan()
		if err != nil {
			t.Fatal(err)
		}
		for pid, p := range procs {
			if p.PPID != cmd.Process.Pid {
				continue
			}
			switch strings.Join(p.Cmdline, " ") {
			case "sleep 62":
				kept = pid
			case "sleep 61":
				other = pid
			}
		}
	}
	if kept == 0 || other == 0 {
		t.Fatal("children did not appear")
	}
	t.Cleanup(func() { _ = syscall.Kill(kept, syscall.SIGKILL) })

	start, err := src.StartTicks(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	include := func(p *procfs.Proc) bool { return p.PID != kept }
	if err := SignalTree(src, cmd.Process.Pid, start, syscall.SIGKILL, true, false, include); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if _, err := src.StartTicks(kept); err != nil {
		t.Fatalf("excluded child was signalled: %v", err)
	}
}
