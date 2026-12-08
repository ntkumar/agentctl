package monitor

import (
	"context"
	"regexp"
	"slices"
	"time"

	"github.com/ntkumar/agentctl/internal/openshell"
	"github.com/ntkumar/agentctl/internal/procfs"
	"github.com/ntkumar/agentctl/internal/sysproc"
	"github.com/ntkumar/agentctl/internal/systemd"
)

const sandboxTimeout = 15 * time.Second

// SandboxLister lists the sandboxes to show beside the agents.
type SandboxLister interface {
	List(ctx context.Context) ([]openshell.Sandbox, error)
}

// runSandboxes polls on its own schedule, so that a slow CLI delays nothing else.
func (m *Monitor) runSandboxes(ctx context.Context) {
	defer m.streams.Done()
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

	namespace := m.o.SandboxNamespace
	if namespace == "" {
		namespace = openshell.DefaultNamespace
	}
	volumes := make(map[string]openshell.Sandbox, len(list))
	for _, s := range list {
		if s.ID != "" {
			volumes[openshell.ChannelVolume(namespace, s.ID)] = s
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.volumes = volumes
	m.followSandboxes(ctx, list, err == nil)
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

// Linking a process to its sandbox. The volume is read from the container's
// first process only: its mounts were made by Docker, while a process further
// down could have a mount namespace of its own making.

var dockerScope = regexp.MustCompile(`^docker-[0-9a-f]{64}\.scope$`)

// scopeVolume is what was read from one container's first process.
type scopeVolume struct {
	pid    int
	start  uint64
	volume string // "" if the container is not a sandbox's
	seen   bool   // used in the current pass
}

// setSandbox records which listed sandbox a process runs in. Requires m.mu.
func (m *Monitor) setSandbox(t *tracked, procs map[int]*procfs.Proc) {
	t.a.Sandbox, t.a.SandboxID = "", ""
	if len(m.volumes) == 0 || !dockerScope.MatchString(t.a.Unit) {
		return
	}
	if s, ok := m.volumes[m.containerVolume(t.unitCgroup, procs)]; ok {
		t.a.Sandbox, t.a.SandboxID = s.Name, s.ID
	}
}

func (m *Monitor) containerVolume(cgroup string, procs map[int]*procfs.Proc) string {
	if c := m.scopes[cgroup]; c != nil {
		// A restarted container keeps its scope name but has a new first process.
		if p := procs[c.pid]; p != nil && p.StartTicks == c.start {
			c.seen = true
			return c.volume
		}
		delete(m.scopes, cgroup)
	}
	reader, ok := m.sys.(sysproc.MountInfoReader)
	if !ok {
		return ""
	}
	first := m.firstProcess(cgroup, procs)
	if first == nil {
		return ""
	}
	info, err := reader.MountInfo(first.PID)
	if err != nil {
		return ""
	}
	c := &scopeVolume{pid: first.PID, start: first.StartTicks, volume: openshell.MountedChannel(info), seen: true}
	m.scopes[cgroup] = c
	return c.volume
}

// firstProcess is the oldest process in a container's cgroup, whose parent is
// outside it. A process added by an exec also has an outside parent, but is
// younger. nil if there is no single answer.
func (m *Monitor) firstProcess(cgroup string, procs map[int]*procfs.Proc) *procfs.Proc {
	var oldest []*procfs.Proc
	for _, pid := range systemd.Members(m.o.CgroupRoot, cgroup) {
		p := procs[pid]
		switch {
		case p == nil:
		case len(oldest) == 0 || p.StartTicks < oldest[0].StartTicks:
			oldest = []*procfs.Proc{p}
		case p.StartTicks == oldest[0].StartTicks:
			oldest = append(oldest, p)
		}
	}
	var found []*procfs.Proc
	for _, p := range oldest {
		if _, _, parent := systemd.UnitFromCgroup(m.sys.Cgroup(p.PPID)); parent != cgroup {
			found = append(found, p)
		}
	}
	if len(found) != 1 {
		return nil
	}
	return found[0]
}

// pruneScopes forgets containers no agent was in during this pass.
func (m *Monitor) pruneScopes() {
	for cgroup, c := range m.scopes {
		if !c.seen {
			delete(m.scopes, cgroup)
			continue
		}
		c.seen = false
	}
}
