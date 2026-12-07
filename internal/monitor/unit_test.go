package monitor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ntkumar/agentctl/internal/classify"
	"github.com/ntkumar/agentctl/internal/control"
	"github.com/ntkumar/agentctl/internal/pricing"
	"github.com/ntkumar/agentctl/internal/procfs"
	"github.com/ntkumar/agentctl/internal/sysproc"
	"github.com/ntkumar/agentctl/internal/systemd"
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

// fakeSystemctl records the calls and says main is every unit's main process.
type fakeSystemctl struct {
	main   int
	calls  []string
	onCall func(verb string) error
}

func (f *fakeSystemctl) run(_ context.Context, args ...string) ([]byte, error) {
	if args[0] == "show" {
		return []byte(fmt.Sprintf("%d\n", f.main)), nil
	}
	f.calls = append(f.calls, strings.Join(args, " "))
	if f.onCall != nil {
		return nil, f.onCall(args[0])
	}
	return nil, nil
}

func TestUnitControls(t *testing.T) {
	user := fmt.Sprintf("/user.slice/user-x.slice/user@%d.service/app.slice/", uint32(os.Getuid()))
	unit := user + "own.service"
	root := t.TempDir()
	src := unitSource{sysproc.NewUnsupported(""), map[int]string{900001: unit}, map[int]bool{}}
	ctl := &fakeSystemctl{main: 900001}
	m, hub := newUnitMonitor(t, src, root)
	m.o.Units = systemd.NewManager(ctl.run)
	freeze := func(v string) {
		putCgroup(t, root, unit, "cgroup.events", "frozen "+v+"\n")
		putCgroup(t, root, unit, "cgroup.freeze", v+"\n")
	}
	freeze("0")
	now := time.Now()
	pass := func() Agent {
		t.Helper()
		now = now.Add(time.Minute)
		m.Tick(now)
		m.resolveUnits(context.Background(), now)
		a := find(hub.Latest(), func(a Agent) bool { return a.Name == "unitfake" })
		if a == nil {
			t.Fatal("agent not found")
		}
		return *a
	}
	do := func(action string, want ...string) {
		t.Helper()
		id := pass().ID
		ctl.calls = nil
		if err := m.Control(id, action, false); err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		if !slices.Equal(ctl.calls, want) {
			t.Fatalf("%s ran %q, want %q", action, ctl.calls, want)
		}
	}

	if a := pass(); !a.UnitControl || !slices.Equal(a.Controls, []string{ActPause, ActTerminate, ActKill}) {
		t.Fatalf("main process of a user service: %+v", a)
	}
	do(ActPause, "freeze -- own.service")
	do(ActTerminate, "stop --no-block -- own.service")
	do(ActKill, "stop --no-block -- own.service", "kill --signal=SIGKILL -- own.service")

	freeze("1")
	if a := pass(); a.Status != StatusPaused || !slices.Equal(a.Controls, []string{ActResume, ActTerminate, ActKill}) {
		t.Fatalf("frozen service: %+v", a)
	}
	ctl.onCall = func(verb string) error {
		if verb == "thaw" {
			freeze("0")
		}
		return nil
	}
	do(ActResume, "thaw -- own.service")
	freeze("1")
	do(ActKill, "thaw -- own.service", "stop --no-block -- own.service", "kill --signal=SIGKILL -- own.service")

	// Frozen through a parent: thawing the unit would not help.
	freeze("0")
	putCgroup(t, root, unit, "cgroup.events", "frozen 1\n")
	if a := pass(); len(a.Controls) != 0 {
		t.Fatalf("frozen through a parent: %+v", a)
	}
	freeze("0")

	// A failed stop never leads to a kill; a kill with nothing left is success.
	ctl.onCall = func(verb string) error {
		if verb == "stop" {
			return errors.New("refused")
		}
		return nil
	}
	id := pass().ID
	ctl.calls = nil
	if err := m.Control(id, ActKill, true); err == nil || len(ctl.calls) != 1 {
		t.Fatalf("kill after a failed stop: %v %q", err, ctl.calls)
	}
	ctl.onCall = func(verb string) error {
		if verb == "kill" {
			ctl.main = 0
			return errors.New("not loaded")
		}
		return nil
	}
	if err := m.Control(pass().ID, ActKill, true); err != nil {
		t.Fatalf("kill of an already stopped unit: %v", err)
	}

	// The identity is checked again when the action runs, not only when offered.
	ctl.onCall, ctl.main = nil, 900001
	id = pass().ID
	ctl.main, ctl.calls = 4, nil
	if err := m.Control(id, ActTerminate, false); !errors.Is(err, control.ErrStale) || len(ctl.calls) != 0 {
		t.Fatalf("no longer the main process: %v %q", err, ctl.calls)
	}
	ctl.main = 900001
	src.cgroups[900001] = user + "other.service"
	if err := m.Control(id, ActTerminate, false); !errors.Is(err, control.ErrStale) || len(ctl.calls) != 0 {
		t.Fatalf("moved to another unit: %v %q", err, ctl.calls)
	}
}

// Only the main process of one of the user's own services is controlled as one.
func TestUnitsNotControlled(t *testing.T) {
	user := fmt.Sprintf("/user.slice/user-x.slice/user@%d.service/app.slice/", uint32(os.Getuid()))
	for name, c := range map[string]struct {
		cgroup, self string
		main         int
	}{
		"not the main process": {user + "term.service", "", 4},
		"a scope":              {user + "term.scope", "", 900001},
		"a system service":     {"/system.slice/x.service", "", 900001},
		"another user":         {"/user.slice/u.slice/user@12345.service/app.slice/x.service", "", 900001},
		"agentctl's own unit":  {user + "agentctl.service", "agentctl.service", 900001},
	} {
		src := unitSource{sysproc.NewUnsupported(""), map[int]string{900001: c.cgroup}, map[int]bool{}}
		m, hub := newUnitMonitor(t, src, t.TempDir())
		m.o.Units = systemd.NewManager((&fakeSystemctl{main: c.main}).run)
		m.selfUnit = c.self
		m.Tick(time.Now())
		m.resolveUnits(context.Background(), time.Now())
		m.Tick(time.Now())
		a := find(hub.Latest(), func(a Agent) bool { return a.Name == "unitfake" })
		if a == nil || a.UnitControl {
			t.Errorf("%s: %+v", name, a)
		}
	}
}
