package sysproc

import (
	"errors"
	"time"

	"github.com/ntkumar/agentctl/internal/netwatch"
	"github.com/ntkumar/agentctl/internal/procfs"
)

// Unsupported is a Source for platforms where agentctl cannot enumerate
// processes. The daemon, dashboard and report API still work; there are simply
// no process-backed agents, and nothing can be controlled.
type Unsupported struct{ msg string }

// NewUnsupported returns a Source that sees no processes and shows msg.
func NewUnsupported(msg string) *Unsupported { return &Unsupported{msg: msg} }

var errUnsupported = errors.New("process inspection is not supported on this platform")

func (u *Unsupported) Notice() string                      { return u.msg }
func (u *Unsupported) BootTime() (time.Time, error)        { return time.Unix(0, 0), nil }
func (u *Unsupported) Scan() (map[int]*procfs.Proc, error) { return map[int]*procfs.Proc{}, nil }
func (u *Unsupported) StartTicks(int) (uint64, error)      { return 0, errUnsupported }
func (u *Unsupported) Cwd(int) string                      { return "" }
func (u *Unsupported) OpenFiles(int) []string              { return nil }
func (u *Unsupported) Environ(int) map[string]string       { return nil }
func (u *Unsupported) Cgroup(int) string                   { return "" }
func (u *Unsupported) LLMConns(*netwatch.Watcher, map[int]*procfs.Proc, func(*procfs.Proc) bool) (map[int][]netwatch.Conn, error) {
	return nil, nil
}
