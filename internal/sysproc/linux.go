package sysproc

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/ntkumar/agentctl/internal/netwatch"
	"github.com/ntkumar/agentctl/internal/procfs"
)

// Linux reads /proc.
type Linux struct{ Root string }

// NewLinux returns a Source over the procfs mounted at root (normally /proc).
func NewLinux(root string) *Linux {
	if root == "" {
		root = "/proc"
	}
	return &Linux{Root: root}
}

func (l *Linux) BootTime() (time.Time, error)        { return procfs.BootTime(l.Root) }
func (l *Linux) Scan() (map[int]*procfs.Proc, error) { return procfs.Scan(l.Root) }
func (l *Linux) StartTicks(pid int) (uint64, error)  { return procfs.StartTicksOf(l.Root, pid) }
func (l *Linux) Environ(pid int) map[string]string   { return procfs.Environ(l.Root, pid) }
func (l *Linux) Cgroup(pid int) string               { return procfs.Cgroup(l.Root, pid) }
func (l *Linux) OpenFiles(pid int) []string {
	return procfs.NonStdTargets(procfs.FDTargets(l.Root, pid))
}

// MountInfo reads at most 1 MiB of the process's mount table.
func (l *Linux) MountInfo(pid int) ([]byte, error) {
	f, err := os.Open(filepath.Join(l.Root, strconv.Itoa(pid), "mountinfo"))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, 1<<20))
}

// Cwd is read eagerly by Scan on Linux; this is only a fallback.
func (l *Linux) Cwd(pid int) string {
	if p, err := procfs.Read(l.Root, pid); err == nil {
		return p.Cwd
	}
	return ""
}

// LLMConns joins /proc/net/tcp sockets to processes through their fd inodes.
// The fd walk is skipped entirely when no LLM socket exists at all.
func (l *Linux) LLMConns(w *netwatch.Watcher, procs map[int]*procfs.Proc, inspectable func(*procfs.Proc) bool) (map[int][]netwatch.Conn, error) {
	snap, err := w.Collect()
	if len(snap) == 0 {
		return nil, err
	}
	out := map[int][]netwatch.Conn{}
	for pid, p := range procs {
		if !inspectable(p) {
			continue
		}
		if cs := snap.ForInodes(procfs.SocketInodes(procfs.FDTargets(l.Root, pid))); len(cs) > 0 {
			out[pid] = cs
		}
	}
	return out, err
}
