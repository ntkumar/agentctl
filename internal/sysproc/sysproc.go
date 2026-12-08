// Package sysproc is the platform seam: everything agentctl needs to know
// about running processes, open files and sockets comes through Source, so the
// monitor is independent of /proc (Linux) versus ps/lsof (macOS).
//
// The calls are shaped by cost. Scan is cheap and covers every process. The
// per-pid calls (Cwd, OpenFiles, Environ, Cgroup) are only made for processes already
// recognised as agents, because on macOS each one is a subprocess. LLMConns is
// one call per tick.
package sysproc

import (
	"fmt"
	"runtime"
	"time"

	"github.com/ntkumar/agentctl/internal/netwatch"
	"github.com/ntkumar/agentctl/internal/procfs"
)

// Source provides process information for one platform.
type Source interface {
	// BootTime is the epoch that Proc.StartTicks counts from (in 1/100 s).
	// Platforms without a boot-relative start time return the Unix epoch and
	// report StartTicks as unix-seconds*100.
	BootTime() (time.Time, error)

	// Scan returns every visible process. Fields a platform cannot supply
	// cheaply (Cwd, Exe) may be empty; see Cwd.
	Scan() (map[int]*procfs.Proc, error)

	// StartTicks re-reads one process's start identity, to guard against PID
	// reuse immediately before signalling it.
	StartTicks(pid int) (uint64, error)

	// Cwd returns the working directory, or "" if unknown.
	Cwd(pid int) string

	// OpenFiles returns the targets of the process's open files above stderr.
	// Used to tie a process to the transcript it has open.
	OpenFiles(pid int) []string

	// Environ returns the environment, or nil if it cannot be read. Only a few
	// keys are consumed (TMUX, TMUX_PANE, CLAUDE_CONFIG_DIR, CODEX_HOME).
	Environ(pid int) map[string]string

	// Cgroup returns the process's cgroup v2 path, or "" where there is none.
	Cgroup(pid int) string

	// LLMConns returns the connections to model endpoints that w recognises,
	// keyed by owning pid. A non-nil error is a warning; any returned map is
	// still valid. inspectable reports whether a process may be examined.
	LLMConns(w *netwatch.Watcher, procs map[int]*procfs.Proc, inspectable func(*procfs.Proc) bool) (map[int][]netwatch.Conn, error)
}

// Noticer is optionally implemented by a Source that has a standing limitation
// worth showing to the user (for example "no process discovery").
type Noticer interface{ Notice() string }

// CwdChecker is optionally implemented by a Source that can tell whether a
// process's working directory path means the same to the daemon. known is false
// when that cannot be determined.
type CwdChecker interface {
	ForeignCwd(pid int) (foreign, known bool)
}

// MountInfoReader is optionally implemented by a Source that can read a
// process's mounts, in the format of /proc/<pid>/mountinfo.
type MountInfoReader interface {
	MountInfo(pid int) ([]byte, error)
}

// New returns the Source for the running OS. procRoot is only used on Linux.
func New(procRoot string) (Source, error) {
	switch runtime.GOOS {
	case "linux":
		return NewLinux(procRoot), nil
	case "darwin":
		return NewPS(), nil
	case "windows":
		return NewUnsupported("Process discovery and controls are not available on Windows yet. Agents that report to the API still appear, and under WSL2 the Linux build sees everything inside WSL."), nil
	}
	return nil, fmt.Errorf("unsupported OS %q: agentctl supports Linux and macOS, plus Windows without process discovery", runtime.GOOS)
}
