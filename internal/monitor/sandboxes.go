package monitor

import (
	"context"
	"slices"
	"time"

	"github.com/ntkumar/agentctl/internal/openshell"
)

const sandboxTimeout = 15 * time.Second

// SandboxLister lists the sandboxes to show beside the agents.
type SandboxLister interface {
	List(ctx context.Context) ([]openshell.Sandbox, error)
}

// runSandboxes polls on its own schedule, so that a slow CLI delays nothing else.
func (m *Monitor) runSandboxes(ctx context.Context) {
	t := time.NewTicker(m.o.SandboxInterval)
	defer t.Stop()
	for {
		m.pollSandboxes(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// pollSandboxes replaces the list. After a failure the list is emptied: an old
// one could show sandboxes that are gone.
func (m *Monitor) pollSandboxes(ctx context.Context) {
	lctx, cancel := context.WithTimeout(ctx, sandboxTimeout)
	defer cancel()
	list, err := m.o.Sandboxes.List(lctx)
	if ctx.Err() != nil {
		return // shutting down
	}
	msg := ""
	if err != nil {
		list, msg = nil, err.Error()
		m.o.Log.Debug("sandbox list failed", "err", err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	changed := msg != m.sandboxErr || !slices.EqualFunc(list, m.sandboxes, sameSandbox)
	m.sandboxes, m.sandboxErr = list, msg
	if changed && !m.lastTick.IsZero() {
		m.o.Hub.PublishState(m.snapshotLocked(time.Now()))
	}
}

func sameSandbox(a, b openshell.Sandbox) bool {
	exit := func(s openshell.Sandbox) (int, bool) {
		if s.ExitCode == nil {
			return 0, false
		}
		return *s.ExitCode, true
	}
	ac, aok := exit(a)
	bc, bok := exit(b)
	a.ExitCode, b.ExitCode = nil, nil
	return a == b && ac == bc && aok == bok
}
