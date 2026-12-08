package monitor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ntkumar/agentctl/internal/openshell"
	"github.com/ntkumar/agentctl/internal/sysproc"
)

// fakeLogs replays the same lines on every connection. A sandbox named "flaky"
// ends its stream; others stay open until cancelled.
type fakeLogs struct {
	mu     sync.Mutex
	lines  map[string][]string
	starts map[string]int
	open   map[string]int
}

func (f *fakeLogs) Follow(ctx context.Context, name string, line func(string)) error {
	f.mu.Lock()
	f.starts[name]++
	f.open[name]++
	lines := f.lines[name]
	f.mu.Unlock()
	defer func() { f.mu.Lock(); f.open[name]--; f.mu.Unlock() }()
	for _, l := range lines {
		line(l)
	}
	if name == "flaky" {
		return errors.New("gone")
	}
	<-ctx.Done()
	return ctx.Err()
}

func (f *fakeLogs) count(m map[string]int, name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return m[name]
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("timed out: " + what)
		}
	}
}

func TestSandboxNetworkEvents(t *testing.T) {
	deny := func(ms int, host string) string {
		return fmt.Sprintf("[1796733555.%03d] [sandbox] [OCSF ] [ocsf] NET:REFUSE [MED] DENIED %s [reason:x]", ms, host)
	}
	noisy := []string{}
	for i := range 50 {
		noisy = append(noisy, deny(i, fmt.Sprintf("h%d.example", i)))
	}
	logs := &fakeLogs{starts: map[string]int{}, open: map[string]int{}, lines: map[string][]string{
		"flaky": {deny(1, "a.example"), deny(1, "b.example"), deny(2, "a.example")},
		"noisy": noisy,
	}}
	m, hub := newUnitMonitor(t, unitSource{Unsupported: &sysproc.Unsupported{}}, t.TempDir())
	list := &fakeSandboxes{list: []openshell.Sandbox{
		{ID: "1", Name: "flaky", Phase: "Ready"},
		{ID: "2", Name: "noisy", Phase: "Ready"},
		{ID: "3", Name: "stopped", Phase: "Stopped"},
	}}
	m.o.Sandboxes, m.o.SandboxLogs, m.streamDelay = list, logs, time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); m.streams.Wait() }()
	m.Tick(time.Now())
	m.pollSandboxes(ctx)

	eventually(t, "reconnects", func() bool { return logs.count(logs.starts, "flaky") >= 4 })
	feed := func(id string) []string {
		var out []string
		for _, e := range hub.Since(0, 0) {
			if e.AgentID == "sandbox:"+id {
				out = append(out, e.Summary)
			}
		}
		return out
	}
	eventually(t, "rate cap", func() bool { return len(feed("2")) == netPerMinute+1 })
	if got := feed("1"); len(got) != 2 {
		t.Errorf("replays and repeats must not be announced again: %q", got)
	}
	if got := feed("2"); !strings.Contains(got[netPerMinute], "only counted") {
		t.Errorf("last event %q", got[netPerMinute])
	}
	m.Tick(time.Now())
	st := hub.Latest().Sandboxes
	if st[0].Denied != 3 || st[0].LastDenied != "denied name lookup a.example" || st[0].LastDeniedAt == nil {
		t.Errorf("replayed lines must not be counted twice: %+v", st[0])
	}
	if st[1].Denied != 50 || st[2].Denied != 0 || logs.count(logs.starts, "stopped") != 0 {
		t.Errorf("counts %+v", st)
	}

	// A failed listing stops the followers but forgets nothing.
	list.err = errors.New("gateway down")
	m.pollSandboxes(ctx)
	eventually(t, "followers stop", func() bool { return logs.count(logs.open, "noisy") == 0 })
	list.err = nil
	m.pollSandboxes(ctx)
	eventually(t, "followers restart", func() bool { return logs.count(logs.open, "noisy") == 1 })
	if got := feed("2"); len(got) != netPerMinute+1 {
		t.Errorf("announced again after an outage: %d", len(got))
	}

	list.list = list.list[:1]
	m.pollSandboxes(ctx)
	eventually(t, "removed sandbox", func() bool { return logs.count(logs.open, "noisy") == 0 })
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.netlog) != 1 {
		t.Errorf("kept state for %d sandboxes", len(m.netlog))
	}
}

func TestSandboxEventTimes(t *testing.T) {
	m, hub := newUnitMonitor(t, unitSource{Unsupported: &sysproc.Unsupported{}}, t.TempDir())
	n := &sandboxNet{announced: map[string]bool{}}
	at := func(when time.Time, host string) openshell.NetEvent {
		return openshell.NetEvent{At: when, Target: host}
	}
	now := time.Now()
	events := []openshell.NetEvent{
		at(now.Add(24*time.Hour), "future.example"),
		at(now, "now.example"),
		at(now.Add(-time.Second), "late.example"), // out of order
	}
	for range 2 { // the second round is a replay
		for _, e := range events {
			m.netEvent(context.Background(), n, "1", "alpha", e)
		}
	}
	got := hub.Since(0, 0)
	if n.denied != 3 || len(got) != 3 {
		t.Fatalf("denied %d, announced %+v", n.denied, got)
	}
	if got[0].Time.After(time.Now()) || n.lastDeniedT.After(time.Now()) {
		t.Errorf("future time kept: %v", got[0].Time)
	}

	for i := range netRecent * 2 {
		n.recent.add(at(now, fmt.Sprint(i)))
	}
	if len(n.recent.set) != netRecent {
		t.Errorf("remembers %d", len(n.recent.set))
	}
}
