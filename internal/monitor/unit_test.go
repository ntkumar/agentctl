package monitor

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ntkumar/agentctl/internal/classify"
	"github.com/ntkumar/agentctl/internal/pricing"
	"github.com/ntkumar/agentctl/internal/procfs"
	"github.com/ntkumar/agentctl/internal/sysproc"
)

// unitSource is two fake processes whose cgroups the test controls.
type unitSource struct {
	*sysproc.Unsupported
	cgroups map[int]string
	exited  map[int]bool
}

func (s unitSource) Scan() (map[int]*procfs.Proc, error) {
	uid := uint32(os.Getuid())
	procs := map[int]*procfs.Proc{
		900001: {PID: 900001, PPID: 1, StartTicks: 10, UID: uid, State: 'S', Cmdline: []string{"unit-fake-agent"}},
		900002: {PID: 900002, PPID: 1, StartTicks: 20, UID: uid, State: 'S', Cmdline: []string{"unit-fake-service"}},
	}
	for pid := range s.exited {
		delete(procs, pid)
	}
	return procs, nil
}
func (s unitSource) StartTicks(pid int) (uint64, error) { return uint64(pid-900000) * 10, nil }
func (s unitSource) Cgroup(pid int) string              { return s.cgroups[pid] }

// putCgroup writes one file of a fake cgroup hierarchy.
func putCgroup(t *testing.T, root, cgroup, name, content string) {
	t.Helper()
	d := filepath.Join(root, cgroup)
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newUnitMonitor(t *testing.T, src unitSource, root string) (*Monitor, *Hub) {
	t.Helper()
	hub := NewHub(100)
	m, err := New(Options{
		Sys: src, CgroupRoot: root, Home: t.TempDir(), Interval: time.Second,
		Classifier: classify.New([]classify.Rule{{Name: "unitfake", Programs: []string{"unit-fake-agent"}}}),
		Prices:     pricing.NewTable(nil), ExitedRetention: time.Minute, ReportTimeout: time.Minute, Hub: hub,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return m, hub
}

func TestOwnUnitAccounting(t *testing.T) {
	const unit = "/system.slice/own.service"
	root := t.TempDir()
	src := unitSource{sysproc.NewUnsupported(""), map[int]string{900001: unit}, map[int]bool{}}
	m, hub := newUnitMonitor(t, src, root)
	agent := func() Agent {
		a := find(hub.Latest(), func(a Agent) bool { return a.Name == "unitfake" })
		if a == nil {
			t.Fatal("agent not found")
		}
		return *a
	}
	put := func(name, content string) { putCgroup(t, root, unit, name, content) }
	put("cgroup.procs", "900001\n999999\n") // the second started after the scan
	put("memory.current", "5000\n")
	put("cpu.stat", "usage_usec 1000000\n")
	start := time.Now()
	m.Tick(start)
	if a := agent(); a.UnitMemory != 5000 || a.CPU != 0 {
		t.Fatalf("first pass: %+v", a)
	}
	put("cpu.stat", "usage_usec 1500000\n") // half a second of CPU in two seconds
	m.Tick(start.Add(2 * time.Second))
	if a := agent(); a.CPU < 24.9 || a.CPU > 25.1 || a.Status != StatusActive {
		t.Fatalf("CPU from the unit: %+v", a)
	}

	put("cgroup.procs", "900001\n900002\n") // shared with an unrelated process
	put("cpu.stat", "usage_usec 9000000\n")
	m.Tick(start.Add(4 * time.Second))
	if a := agent(); a.UnitMemory != 0 || a.CPU != 0 {
		t.Fatalf("shared unit used for accounting: %+v", a)
	}
	put("cgroup.procs", "900001\n") // its own again: no delta across the gap
	m.Tick(start.Add(6 * time.Second))
	if a := agent(); a.UnitMemory != 5000 || a.CPU != 0 {
		t.Fatalf("stale reading reused: %+v", a)
	}
}

// A frozen service must not be killed: with Restart= systemd gets stuck.
func TestFrozenServiceIsNotKillable(t *testing.T) {
	const unit = "/system.slice/cold.service"
	root := t.TempDir()
	src := unitSource{sysproc.NewUnsupported(""), map[int]string{900001: unit}, map[int]bool{}}
	m, hub := newUnitMonitor(t, src, root)
	putCgroup(t, root, unit, "cgroup.events", "frozen 0\n")
	m.Tick(time.Now())
	a := find(hub.Latest(), func(a Agent) bool { return a.Name == "unitfake" })
	if a == nil || !slices.Contains(a.Controls, ActKill) {
		t.Fatalf("running service agent: %+v", a)
	}
	putCgroup(t, root, unit, "cgroup.events", "frozen 1\n")
	// frozen after the last pass: refused although the snapshot still offers it
	if err := m.Control(a.ID, ActKill, true); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("kill of a newly frozen service: %v", err)
	}
	m.Tick(time.Now())
	a = find(hub.Latest(), func(a Agent) bool { return a.Name == "unitfake" })
	if a == nil || a.Status != StatusPaused || len(a.Controls) != 0 {
		t.Fatalf("frozen service agent: %+v", a)
	}
}

func TestFrozenAgents(t *testing.T) {
	const unit = "/system.slice/cold.scope"
	root := t.TempDir()
	src := unitSource{sysproc.NewUnsupported(""), map[int]string{900001: unit, 900002: unit + "/sub"}, map[int]bool{}}
	m, hub := newUnitMonitor(t, src, root)
	freeze := func(v string) {
		putCgroup(t, root, unit, "cgroup.events", "frozen "+v+"\n")
		putCgroup(t, root, unit+"/sub", "cgroup.events", "frozen "+v+"\n")
	}
	if err := m.Ingest(Report{ID: "svc", Name: "Service", PID: 900002, Status: StatusWaiting, StatusNote: "for approval"}); err != nil {
		t.Fatal(err)
	}
	get := func(id func(Agent) bool) Agent {
		a := find(hub.Latest(), id)
		if a == nil {
			t.Fatal("agent not found")
		}
		return *a
	}
	proc := func(a Agent) bool { return a.Name == "unitfake" }
	report := func(a Agent) bool { return a.ID == "r:svc" }

	freeze("1")
	m.Tick(time.Now())
	m.Tick(time.Now().Add(time.Hour)) // long past the report timeouts
	for _, a := range []Agent{get(proc), get(report)} {
		if a.Status != StatusPaused || a.StatusNote != frozenNote || !slices.Equal(a.Controls, []string{ActKill}) || a.ExitedAt != nil {
			t.Fatalf("frozen agent: %+v", a)
		}
	}
	if err := m.Control(get(proc).ID, ActResume, false); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("resume of a frozen agent: %v", err)
	}

	freeze("0")
	m.Tick(time.Now())
	if a := get(proc); a.Status == StatusPaused || !slices.Contains(a.Controls, ActPause) {
		t.Fatalf("thawed agent: %+v", a)
	}
	if a := get(report); a.Status == StatusPaused || a.StatusNote == frozenNote {
		t.Fatalf("thawed report agent: %+v", a)
	}
}

func TestAgentsShowTheirSystemdUnit(t *testing.T) {
	const mgr = "/user.slice/user-1000.slice/user@1000.service/app.slice/"
	src := unitSource{sysproc.NewUnsupported(""), map[int]string{
		900001: mgr + "term.scope",
		900002: "/system.slice/worker.service",
	}, map[int]bool{}}
	m, hub := newUnitMonitor(t, src, t.TempDir())
	// A reporting agent that declares a PID gets the unit of that process.
	if err := m.Ingest(Report{ID: "svc", Name: "Service", PID: 900002}); err != nil {
		t.Fatal(err)
	}
	check := func(pred func(Agent) bool, unit, scope string) {
		t.Helper()
		a := find(hub.Latest(), pred)
		if a == nil || a.Unit != unit || a.UnitScope != scope {
			t.Fatalf("want unit %q (%q), got %+v", unit, scope, a)
		}
	}
	proc := func(a Agent) bool { return a.Name == "unitfake" }
	report := func(a Agent) bool { return a.ID == "r:svc" }

	m.Tick(time.Now())
	check(proc, "term.scope", "user")
	check(report, "worker.service", "system")

	src.cgroups[900001] = mgr + "moved.service" // moved after discovery
	src.exited[900002] = true                   // no verified process any more, so no unit
	m.Tick(time.Now())
	check(proc, "moved.service", "user")
	check(report, "", "")
}
