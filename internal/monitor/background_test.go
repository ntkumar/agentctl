package monitor

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ntkumar/agentctl/internal/classify"
	"github.com/ntkumar/agentctl/internal/netwatch"
	"github.com/ntkumar/agentctl/internal/pricing"
	"github.com/ntkumar/agentctl/internal/procfs"
	"github.com/ntkumar/agentctl/internal/sysproc"
)

const (
	origSID = "11111111-1111-4111-8111-111111111111"
	forkSID = "22222222-2222-4222-8222-222222222222"
)

// bgSource is a Claude Code session whose conversation moved to the background:
// the process tree it leaves, with the argv[0] values it shows.
type bgSource struct {
	*sysproc.Unsupported
	cwd      string
	original bool // the session that started the daemon is still running
}

func (s bgSource) Scan() (map[int]*procfs.Proc, error) {
	const bin = "/home/u/.local/share/claude/versions/9.9.9"
	fork := []string{"--session-id", forkSID, "--fork-session", "--resume", "/home/u/.claude/projects/p/" + origSID + ".jsonl"}
	uid := uint32(os.Getuid())
	procs := map[int]*procfs.Proc{}
	add := func(pid, ppid int, argv ...string) {
		procs[pid] = &procfs.Proc{PID: pid, PPID: ppid, StartTicks: uint64(pid - 910000), UID: uid, State: 'S', RSSBytes: 100, Cwd: s.cwd, Cmdline: argv}
	}
	daemonParent := 1
	if s.original {
		add(910001, 1, "claude")
		daemonParent = 910001
	}
	add(910002, daemonParent, "/home/u/.local/bin/claude", "daemon", "run", "--origin", "transient")
	add(910003, 910002, "claude bg-pty-host", "--bg-pty-host", "/tmp/spare.sock", "200", "50", "--", bin, "--bg-spare", "/tmp/claim.sock")
	add(910004, 910003, "claude bg-spare", "--bg-spare", "/tmp/claim.sock")
	add(910005, 910002, append([]string{"claude bg-pty-host", "--bg-pty-host", "/tmp/pty.sock", "162", "36", "--", bin}, fork...)...)
	add(910006, 910005, append([]string{bin}, fork...)...)
	add(910007, 910006, bin, "-p", "a tool call") // part of the background session
	return procs, nil
}

func (s bgSource) OpenFiles(pid int) []string {
	switch pid {
	case 910001:
		return []string{"/tmp/claude-1000/p/" + origSID + "/tasks/a.output"}
	case 910006:
		return []string{"/tmp/claude-1000/p/" + forkSID + "/tasks/b.output"}
	}
	return nil
}

// LLMConns reports a model connection from the daemon and from each helper.
func (s bgSource) LLMConns(*netwatch.Watcher, map[int]*procfs.Proc, func(*procfs.Proc) bool) (map[int][]netwatch.Conn, error) {
	conns := map[int][]netwatch.Conn{}
	for _, pid := range []int{910002, 910003, 910004, 910005} {
		conns[pid] = []netwatch.Conn{{Host: "api.anthropic.com", Remote: "192.0.2.1:443"}}
	}
	return conns, nil
}

func TestBackgroundSessionsAreSeparateAgents(t *testing.T) {
	home, cwd := t.TempDir(), "/work/proj"
	dir := filepath.Join(home, ".claude", "projects", "-work-proj")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	line := func(id string, at time.Time) string {
		return `{"type":"assistant","timestamp":"` + at.UTC().Format(time.RFC3339) + `","requestId":"r` + id + `","message":{"id":"m` + id +
			`","role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":10,"output_tokens":1}}}` + "\n"
	}
	// The fake boot time is the epoch, so the processes started in 1970.
	before, after := time.Unix(0, 0).Add(-time.Hour), time.Now()
	for sid, content := range map[string]string{
		origSID: line("1", before),
		forkSID: line("1", before) + line("2", after), // the fork copies the original's response
	} {
		if err := os.WriteFile(filepath.Join(dir, sid+".jsonl"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	for _, original := range []bool{true, false} {
		m, err := New(Options{
			Sys: bgSource{sysproc.NewUnsupported(""), cwd, original}, Home: home, Interval: time.Second,
			Classifier: classify.New(nil), Net: &netwatch.Watcher{}, Prices: pricing.NewTable(nil), ExitedRetention: time.Minute,
			ReportTimeout: time.Minute, Hub: NewHub(100), Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		m.Tick(time.Now())
		byPID := map[int]Agent{}
		for _, a := range m.snapshotLocked(time.Now()).Agents {
			byPID[a.PID] = a
		}
		want := map[int]string{910006: forkSID}
		if original {
			want[910001] = origSID
		}
		if len(byPID) != len(want) {
			t.Fatalf("original=%v: agents %v, want %v", original, byPID, want)
		}
		for pid, sid := range want {
			a := byPID[pid]
			if len(a.Conns) != 0 {
				t.Errorf("original=%v pid %d: credited with the daemon's connections %v", original, pid, a.Conns)
			}
			if a.Session == nil || a.Session.ID != sid || a.Session.Requests != 1 {
				t.Errorf("original=%v pid %d: session %+v, want %s with 1 request", original, pid, a.Session, sid)
			}
		}
		if bg := byPID[910006]; bg.Procs != 2 {
			t.Errorf("background session has %d processes, want itself and its child", bg.Procs)
		}
		if a := byPID[910001]; original && (a.Procs != 1 || a.RSS != 100) {
			t.Errorf("original session includes the daemon's tree: procs %d rss %d", a.Procs, a.RSS)
		}
	}
}
