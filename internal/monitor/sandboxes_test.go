package monitor

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ntkumar/agentctl/internal/openshell"
	"github.com/ntkumar/agentctl/internal/sysproc"
)

type fakeSandboxes struct {
	list []openshell.Sandbox
	err  error
}

func (f *fakeSandboxes) List(context.Context) ([]openshell.Sandbox, error) { return f.list, f.err }

func TestSandboxesInSnapshot(t *testing.T) {
	m, hub := newUnitMonitor(t, unitSource{Unsupported: &sysproc.Unsupported{}}, t.TempDir())
	f := &fakeSandboxes{list: []openshell.Sandbox{{Name: "alpha", Phase: "Ready"}}}
	m.o.Sandboxes = f
	warned := func() bool {
		return slices.ContainsFunc(hub.Latest().Warnings, func(w string) bool { return strings.Contains(w, "gateway down") })
	}

	m.pollSandboxes(context.Background())
	if hub.Latest() != nil {
		t.Fatal("published before the first scan")
	}
	m.Tick(time.Now())
	if got := hub.Latest().Sandboxes; len(got) != 1 || got[0].Name != "alpha" {
		t.Fatalf("sandboxes %+v", got)
	}

	f.err = errors.New("gateway down")
	m.pollSandboxes(context.Background())
	m.Tick(time.Now()) // a scan resets its own warnings, not this one
	if st := hub.Latest(); len(st.Sandboxes) != 0 || !warned() {
		t.Fatalf("after failure: %+v %q", st.Sandboxes, st.Warnings)
	}

	f.err = nil
	m.pollSandboxes(context.Background())
	if st := hub.Latest(); len(st.Sandboxes) != 1 || warned() {
		t.Fatalf("after recovery: %+v %q", st.Sandboxes, st.Warnings)
	}
}
