package monitor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ntkumar/agentctl/internal/control"
	"github.com/ntkumar/agentctl/internal/systemd"
)

// An agent that is the main process of its own user service is controlled
// through systemd, so that an action covers the whole service and Restart= does
// not undo it. Anything less certain keeps the process-tree signals: stopping a
// unit that merely contains the agent could take down a terminal or multiplexer.

const (
	unitRecheck = 30 * time.Second // how long "not the main process" is believed
	unitTimeout = 10 * time.Second
)

// eligibleUnit reports whether the unit of a process in cgroup could be one
// agentctl may control: a service of its own user manager, other than itself.
func (m *Monitor) eligibleUnit(cgroup string) bool {
	unit, scope, _ := systemd.UnitFromCgroup(cgroup)
	return m.o.Units != nil && scope == systemd.ScopeUser && strings.HasSuffix(unit, ".service") &&
		unit != m.selfUnit && strings.Contains(cgroup, fmt.Sprintf("/user@%d.service/", m.uid))
}

// managed reports whether the agent is known to be its unit's main process.
func (t *tracked) managed() bool { return t.unitEligible && t.mainOf == t.a.Unit }

// resolveUnits asks systemd which candidate agents are the main process of their
// service. It runs systemctl, so it must not be called with m.mu held.
func (m *Monitor) resolveUnits(ctx context.Context, now time.Time) {
	type candidate struct {
		t    *tracked
		unit string
		pid  int
	}
	var todo []candidate
	m.mu.Lock()
	for _, t := range m.tracked {
		if t.a.ExitedAt != nil || !t.unitEligible || t.managed() ||
			(t.askedUnit == t.a.Unit && now.Sub(t.askedAt) < unitRecheck) {
			continue
		}
		t.askedUnit, t.askedAt = t.a.Unit, now
		todo = append(todo, candidate{t, t.a.Unit, t.a.PID})
	}
	m.mu.Unlock()
	if len(todo) == 0 {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, unitTimeout)
	defer cancel()
	var found []candidate
	for _, c := range todo {
		main, err := m.o.Units.MainPID(ctx, c.unit)
		if err != nil {
			m.o.Log.Debug("unit lookup failed", "unit", c.unit, "err", err)
		} else if main == c.pid {
			found = append(found, c)
		}
	}
	if len(found) == 0 {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range found {
		c.t.mainOf = c.unit
		if c.t.a.ExitedAt == nil && c.t.a.Unit == c.unit && len(c.t.a.Controls) > 0 {
			c.t.a.UnitControl = true
			c.t.a.Controls = unitControls(c.t, c.t.stopped, m.o.CgroupRoot)
		}
	}
	m.o.Hub.PublishState(m.snapshotLocked(now))
}

// unitControls are the actions for a managed agent. stopped is true when the
// process was stopped by a signal.
func unitControls(t *tracked, stopped bool, cgroupRoot string) []string {
	var c []string
	switch {
	case t.frozen && !systemd.SelfFrozen(cgroupRoot, t.unitCgroup):
		// Frozen through a parent slice: nothing done to this unit can help.
	case t.frozen || stopped:
		c = []string{ActResume, ActTerminate, ActKill}
	default:
		c = []string{ActPause, ActTerminate, ActKill}
	}
	if t.a.TmuxPane != "" {
		c = append(c, ActFocus)
	}
	return c
}

// controlUnit performs an action on the service whose main process is pid. Like
// signalOne, it re-checks the identity immediately before acting.
func (m *Monitor) controlUnit(action, unit string, pid int, start uint64) error {
	ctx, cancel := context.WithTimeout(context.Background(), unitTimeout)
	defer cancel()

	if now, err := m.sys.StartTicks(pid); err != nil || now != start {
		return control.ErrStale
	}
	cgroup := m.sys.Cgroup(pid)
	current, _, unitCgroup := systemd.UnitFromCgroup(cgroup)
	if current != unit || !m.eligibleUnit(cgroup) {
		return control.ErrStale
	}
	if main, err := m.o.Units.MainPID(ctx, unit); err != nil {
		return err
	} else if main != pid {
		return control.ErrStale
	}

	// systemd refuses to stop a frozen unit, and killing one that has Restart=
	// leaves it stuck, so everything but a pause starts with a thaw.
	thaw := func() error {
		if !systemd.Frozen(m.o.CgroupRoot, unitCgroup) {
			return nil
		}
		if !systemd.SelfFrozen(m.o.CgroupRoot, unitCgroup) {
			return errors.New("frozen through a parent slice; thaw that first")
		}
		return m.o.Units.Thaw(ctx, unit)
	}

	switch action {
	case ActPause:
		return m.o.Units.Freeze(ctx, unit)
	case ActResume:
		if err := thaw(); err != nil {
			return err
		}
		procs, err := m.sys.Scan()
		if err != nil {
			return err
		}
		if p := procs[pid]; p != nil && (p.State == 'T' || p.State == 't') {
			return control.SignalTree(m.sys, pid, start, sigCont, true, true, ownTree)
		}
		return nil
	case ActTerminate:
		if err := thaw(); err != nil {
			return err
		}
		return m.o.Units.Stop(ctx, unit)
	case ActKill:
		if err := thaw(); err != nil {
			return err
		}
		// Stop first so that Restart= cannot bring the service back, then do not
		// wait for it to finish politely. A failed stop must not lead to a kill.
		if err := m.o.Units.Stop(ctx, unit); err != nil {
			return err
		}
		if err := m.o.Units.Kill(ctx, unit); err != nil {
			// A service that obeyed the stop at once has nothing left to kill.
			if main, lookup := m.o.Units.MainPID(ctx, unit); lookup != nil || main == pid {
				return err
			}
		}
		return nil
	}
	return ErrNotAllowed
}
