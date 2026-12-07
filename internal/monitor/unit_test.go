package monitor

import (
	"io"
	"log/slog"
	"os"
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

func TestAgentsShowTheirSystemdUnit(t *testing.T) {
	const mgr = "/user.slice/user-1000.slice/user@1000.service/app.slice/"
	src := unitSource{sysproc.NewUnsupported(""), map[int]string{
		900001: mgr + "term.scope",
		900002: "/system.slice/worker.service",
	}, map[int]bool{}}
	hub := NewHub(100)
	m, err := New(Options{
		Sys: src, Home: t.TempDir(), Interval: time.Second,
		Classifier: classify.New([]classify.Rule{{Name: "unitfake", Programs: []string{"unit-fake-agent"}}}),
		Prices:     pricing.NewTable(nil), ExitedRetention: time.Minute, ReportTimeout: time.Minute, Hub: hub,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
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
