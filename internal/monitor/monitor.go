// Package monitor discovers agents, tracks their state and feeds the hub.
package monitor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ntkumar/agentctl/internal/classify"
	"github.com/ntkumar/agentctl/internal/control"
	"github.com/ntkumar/agentctl/internal/netwatch"
	"github.com/ntkumar/agentctl/internal/openshell"
	"github.com/ntkumar/agentctl/internal/pricing"
	"github.com/ntkumar/agentctl/internal/procfs"
	"github.com/ntkumar/agentctl/internal/sysproc"
	"github.com/ntkumar/agentctl/internal/systemd"
	"github.com/ntkumar/agentctl/internal/transcript"
)

// Agent kinds.
const (
	KindAgent    = "agent"    // coding-agent CLI
	KindMCP      = "mcp"      // MCP server process
	KindLLM      = "llm"      // other process talking to a model API
	KindPlatform = "platform" // self-reported via the ingest API
)

// Statuses.
const (
	StatusActive  = "active"
	StatusWaiting = "waiting"
	StatusIdle    = "idle"
	StatusPaused  = "paused"
	StatusExited  = "exited"
	StatusStale   = "stale"
	StatusZombie  = "zombie"
	StatusError   = "error"
)

// Control actions.
const (
	ActPause     = "pause"
	ActResume    = "resume"
	ActTerminate = "terminate"
	ActKill      = "kill"
	ActFocus     = "focus"
)

// Agent is the public view of one monitored entity.
type Agent struct {
	ID           string              `json:"id"`
	Source       string              `json:"source"` // process | report
	Kind         string              `json:"kind"`
	Name         string              `json:"name"`
	PID          int                 `json:"pid,omitempty"`
	ParentID     string              `json:"parent_id,omitempty"`
	Cmdline      string              `json:"cmdline,omitempty"`
	Exe          string              `json:"exe,omitempty"`
	Cwd          string              `json:"cwd,omitempty"`
	User         uint32              `json:"uid"`
	TTY          string              `json:"tty,omitempty"`
	TmuxPane     string              `json:"tmux_pane,omitempty"`
	ForeignCwd   bool                `json:"foreign_cwd,omitempty"`  // Cwd is not that directory here (container)
	Unit         string              `json:"unit,omitempty"`         // systemd service or scope (Linux)
	UnitScope    string              `json:"unit_scope,omitempty"`   // system | user
	UnitMemory   uint64              `json:"unit_memory,omitempty"`  // bytes incl. file cache; only for a unit of the agent's own
	UnitControl  bool                `json:"unit_control,omitempty"` // controls act on the whole unit
	Sandbox      string              `json:"sandbox,omitempty"`      // OpenShell sandbox name (Docker driver)
	SandboxID    string              `json:"sandbox_id,omitempty"`
	StartedAt    time.Time           `json:"started_at"`
	ExitedAt     *time.Time          `json:"exited_at,omitempty"`
	Status       string              `json:"status"`
	StatusNote   string              `json:"status_note,omitempty"`
	CPU          float64             `json:"cpu"`   // % of one core, whole process tree
	RSS          uint64              `json:"rss"`   // bytes, whole process tree
	Procs        int                 `json:"procs"` // process tree size
	Conns        []netwatch.Conn     `json:"conns,omitempty"`
	Session      *transcript.Session `json:"session,omitempty"`
	Model        string              `json:"model,omitempty"`
	Usage        pricing.Usage       `json:"usage"`
	CostUSD      float64             `json:"cost_usd"`
	Unpriced     bool                `json:"unpriced,omitempty"`
	LastActivity time.Time           `json:"last_activity,omitempty"`
	Meta         map[string]string   `json:"meta,omitempty"`
	Controls     []string            `json:"controls"`
}

// Totals summarises a snapshot.
type Totals struct {
	Agents   int     `json:"agents"`
	Active   int     `json:"active"`
	Waiting  int     `json:"waiting"`
	MCP      int     `json:"mcp"`
	LLM      int     `json:"llm"`
	Platform int     `json:"platform"`
	Tokens   int64   `json:"tokens"`
	CostUSD  float64 `json:"cost_usd"`
	Unpriced bool    `json:"unpriced"`
}

// State is a full snapshot.
type State struct {
	GeneratedAt time.Time `json:"generated_at"`
	Agents      []Agent   `json:"agents"`
	Totals      Totals    `json:"totals"`
	Warnings    []string  `json:"warnings,omitempty"`
	// Sandboxes are OpenShell sandboxes, when that is configured.
	Sandboxes []SandboxState `json:"sandboxes,omitempty"`
}

// Options configures a Monitor.
type Options struct {
	CgroupRoot      string           // cgroup v2 mount; default systemd.DefaultCgroupRoot
	Units           *systemd.Manager // default systemd.UserManager(); nil if there is no systemctl
	ProcRoot        string           // Linux procfs mount; ignored elsewhere
	Sys             sysproc.Source   // nil selects the source for the running OS
	Home            string
	Interval        time.Duration
	Classifier      *classify.Classifier
	Net             *netwatch.Watcher // nil disables network detection
	Prices          *pricing.Table
	IgnoreComms     []string
	ExitedRetention time.Duration
	ReportTimeout   time.Duration
	Hub             *Hub
	Log             *slog.Logger
	// OnReport, if set, receives each accepted report's usage, in the order the
	// reports were applied. It is called without the monitor's state lock held.
	OnReport func(ReportSample)
	// Sandboxes, if set, is polled every SandboxInterval while Run runs.
	Sandboxes        SandboxLister
	SandboxInterval  time.Duration
	SandboxNamespace string // the gateway's sandbox_label; default openshell.DefaultNamespace
	SandboxLogs      LogFollower
}

type tracked struct {
	a          Agent
	startTicks uint64
	argv       []string
	tsKind     string // transcript format
	env        map[string]string
	tmuxPane   string // from env
	tailer     *transcript.Tailer
	sidPending bool // session id known from fds but file not written yet
	seenConns  map[string]bool
	cwdTried   bool // Cwd comes from a lazy per-pid lookup on some platforms
	lastSeen   time.Time

	unitCgroup  string // cgroup of the process's systemd unit
	frozen      bool   // stopped by the cgroup freezer
	usageCgroup string // unit that usageUsec was read from; empty if none
	usageUsec   uint64
	thawStatus  string // a reporting agent's status from before it was frozen
	thawNote    string

	unitEligible bool   // the unit is one agentctl may control
	mainOf       string // unit this process was confirmed to be the main process of
	askedUnit    string // last unit asked about, and when
	askedAt      time.Time
	stopped      bool // stopped by a signal, as of the last pass
}

// Monitor owns all discovery state. Exported methods are goroutine-safe.
type Monitor struct {
	sandboxes  []openshell.Sandbox // guarded by mu, as is sandboxErr
	sandboxErr string
	volumes    map[string]openshell.Sandbox // channel volume name -> sandbox
	scopes     map[string]*scopeVolume      // by container cgroup

	netlog      map[string]*sandboxNet // by sandbox id; guarded by mu, as is streamsFull
	streamsFull bool
	streams     sync.WaitGroup // sandbox polling and log followers
	streamDelay time.Duration  // first reconnect delay

	o        Options
	sys      sysproc.Source
	selfPID  int
	selfUnit string // agentctl's own systemd unit, which it never controls
	uid      uint32
	bootTime time.Time
	ignore   map[string]bool
	codexIdx *transcript.CodexIndex
	kick     chan struct{}

	ingestMu sync.Mutex // orders reports end to end, including OnReport
	mu       sync.Mutex
	tracked  map[string]*tracked
	prevCPU  map[string]uint64 // proc key -> ticks
	lastTick time.Time
	warnings []string
	notice   string // standing limitation of this platform, shown with every snapshot
}

// New validates options and builds a Monitor.
func New(o Options) (*Monitor, error) {
	if o.ProcRoot == "" {
		o.ProcRoot = "/proc"
	}
	if o.CgroupRoot == "" {
		o.CgroupRoot = systemd.DefaultCgroupRoot
	}
	if o.Units == nil {
		o.Units = systemd.UserManager()
	}
	if o.Hub == nil || o.Classifier == nil || o.Prices == nil {
		return nil, errors.New("monitor: Hub, Classifier and Prices are required")
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.SandboxInterval <= 0 {
		o.SandboxInterval = 10 * time.Second
	}
	if o.Sys == nil {
		s, err := sysproc.New(o.ProcRoot)
		if err != nil {
			return nil, err
		}
		o.Sys = s
	}
	notice := ""
	if n, ok := o.Sys.(sysproc.Noticer); ok {
		notice = n.Notice()
	}
	bt, err := o.Sys.BootTime()
	if err != nil {
		return nil, fmt.Errorf("monitor: boot time: %w", err)
	}
	ig := map[string]bool{}
	for _, c := range o.IgnoreComms {
		ig[c] = true
	}
	selfUnit, _, _ := systemd.UnitFromCgroup(o.Sys.Cgroup(os.Getpid()))
	return &Monitor{
		selfUnit: selfUnit,
		o:        o, sys: o.Sys, notice: notice, selfPID: os.Getpid(), uid: uint32(os.Getuid()), bootTime: bt, ignore: ig,
		codexIdx: transcript.NewCodexIndex(), kick: make(chan struct{}, 1),
		tracked: map[string]*tracked{}, prevCPU: map[string]uint64{}, scopes: map[string]*scopeVolume{},
		netlog: map[string]*sandboxNet{}, streamDelay: streamMin,
	}, nil
}

// Run ticks until ctx is cancelled, then waits for what it started.
func (m *Monitor) Run(ctx context.Context) {
	t := time.NewTicker(m.o.Interval)
	defer t.Stop()
	pass := func() {
		m.Tick(time.Now())
		m.resolveUnits(ctx, time.Now()) // after Tick: it runs systemctl
	}
	pass()
	if m.o.Sandboxes != nil {
		m.streams.Add(1)
		go m.runSandboxes(ctx) // after the first pass, so there is a snapshot to add to
	}
	for {
		select {
		case <-ctx.Done():
			m.streams.Wait() // so that no CLI process is left running
			return
		case <-t.C:
		case <-m.kick:
		}
		pass()
	}
}

// Kick requests an immediate refresh (coalesced).
func (m *Monitor) Kick() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

func (m *Monitor) canInspect(p *procfs.Proc) bool { return m.uid == 0 || p.UID == m.uid }

func (m *Monitor) startTime(ticks uint64) time.Time {
	// Split into whole seconds and a remainder: ticks*time.Second alone overflows
	// int64 when ticks is unix-seconds*100, as on macOS.
	return m.bootTime.Add(time.Duration(ticks/procfs.ClockTicks)*time.Second + time.Duration(ticks%procfs.ClockTicks)*time.Second/procfs.ClockTicks)
}

func (m *Monitor) emit(t *tracked, typ, summary string, at time.Time, sub bool) {
	m.o.Hub.Emit(Event{Time: at, AgentID: t.a.ID, AgentName: t.a.Name, Type: typ, Summary: summary, Sub: sub})
}

// Tick performs one discovery pass and publishes a snapshot.
func (m *Monitor) Tick(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.warnings = m.warnings[:0]

	procs, err := m.sys.Scan()
	if err != nil {
		m.warnings = append(m.warnings, "proc scan failed: "+err.Error())
		m.o.Hub.PublishState(m.snapshotLocked(now))
		return
	}
	children := make(map[int][]int, len(procs))
	for pid, p := range procs {
		if classify.IsClaudeDaemon(p.Cmdline) {
			continue // its tree is not part of whatever started it
		}
		children[p.PPID] = append(children[p.PPID], pid)
	}

	// 1. Classify.
	classified := map[int]*classify.Result{}
	for pid, p := range procs {
		if pid == m.selfPID || len(p.Cmdline) == 0 { // kernel threads have no cmdline
			continue
		}
		if r := m.o.Classifier.Classify(p.Cmdline); r != nil {
			classified[pid] = r
		}
	}
	for pid, r := range classified { // child processes of the same agent are not separate agents
		if r.Kind != classify.KindAgent {
			continue
		}
		for anc := procs[pid].PPID; anc > 1; {
			ap := procs[anc]
			if ap != nil && classify.IsClaudeDaemon(ap.Cmdline) {
				break // a background session, not part of the one that started the daemon
			}
			if ar, ok := classified[anc]; ok && ar.Kind == classify.KindAgent && ar.Name == r.Name {
				delete(classified, pid)
				break
			}
			if ap == nil {
				break
			}
			anc = ap.PPID
		}
	}
	nearest := func(pid int, kinds ...string) int {
		for anc := pid; anc > 1; {
			if r, ok := classified[anc]; ok {
				for _, k := range kinds {
					if r.Kind == k {
						return anc
					}
				}
			}
			p := procs[anc]
			if p == nil || classify.IsClaudeDaemon(p.Cmdline) {
				return 0 // what the daemon runs belongs to nothing above it
			}
			anc = p.PPID
		}
		return 0
	}
	// daemonOwned: the Claude daemon, or a helper of it outside any session.
	daemonOwned := func(pid int) bool {
		for p := procs[pid]; p != nil && p.PID > 1; p = procs[p.PPID] {
			if classify.IsClaudeDaemon(p.Cmdline) {
				return true
			}
		}
		return false
	}

	// Report agents that declared a PID own that PID's subtree.
	reportByPID := map[int]*tracked{}
	for _, t := range m.tracked {
		if t.a.Source == "report" && t.a.PID > 0 && t.a.ExitedAt == nil {
			if p := procs[t.a.PID]; p != nil && p.StartTicks == t.startTicks {
				reportByPID[t.a.PID] = t
			}
		}
	}
	nearestReport := func(pid int) *tracked {
		for anc := pid; anc > 1; {
			if t := reportByPID[anc]; t != nil {
				return t
			}
			p := procs[anc]
			if p == nil {
				return nil
			}
			anc = p.PPID
		}
		return nil
	}

	// 2. Network attribution.
	connsByPID := map[int][]netwatch.Conn{}
	reportConns := map[*tracked][]netwatch.Conn{}
	if m.o.Net != nil {
		conns, err := m.sys.LLMConns(m.o.Net, procs, m.canInspect)
		if err != nil {
			m.warnings = append(m.warnings, "network scan failed: "+err.Error())
		}
		for pid, cs := range conns {
			p := procs[pid]
			if p == nil || pid == m.selfPID {
				continue
			}
			if owner := nearest(pid, classify.KindAgent, classify.KindMCP); owner != 0 {
				connsByPID[owner] = append(connsByPID[owner], cs...)
			} else if daemonOwned(pid) {
				continue
			} else if rt := nearestReport(pid); rt != nil {
				reportConns[rt] = append(reportConns[rt], cs...)
			} else if !m.ignore[p.Comm] {
				classified[pid] = &classify.Result{Kind: KindLLM, Name: p.Comm}
				connsByPID[pid] = append(connsByPID[pid], cs...)
			}
		}
	}

	// 3. Upsert process-backed entries.
	dt := now.Sub(m.lastTick).Seconds()
	nextCPU := make(map[string]uint64, len(m.prevCPU))
	for _, p := range procs {
		nextCPU[p.Key()] = p.CPUTicks()
	}
	seen := map[string]bool{}
	var withTranscripts []*tracked
	for pid, r := range classified {
		p := procs[pid]
		id := fmt.Sprintf("p:%d:%d", pid, p.StartTicks)
		seen[id] = true
		t := m.tracked[id]
		if t == nil {
			t = &tracked{startTicks: p.StartTicks, argv: p.Cmdline, tsKind: r.Transcript, seenConns: map[string]bool{}}
			if m.canInspect(p) {
				t.env = m.sys.Environ(pid)
			}
			t.a = Agent{
				ID: id, Source: "process", Kind: r.Kind, Name: r.Name, PID: pid,
				Cmdline: RedactArgs(p.Cmdline), Exe: p.Exe, Cwd: p.Cwd, User: p.UID,
				TTY: p.TTY, StartedAt: m.startTime(p.StartTicks),
			}
			if _, pane, ok := control.TmuxTarget(t.env); ok {
				t.tmuxPane = pane
			}
			m.tracked[id] = t
			m.emit(t, "lifecycle", "discovered "+kindLabel(r.Kind)+" pid "+fmt.Sprint(pid), now, false)
		}
		t.lastSeen = now
		m.setUnit(t, pid) // every pass: a process can be moved to a new unit after it starts
		m.setSandbox(t, procs)
		if p.Cwd != "" {
			t.a.Cwd = p.Cwd
		} else if !t.cwdTried && m.canInspect(p) { // platforms where Scan cannot supply it cheaply
			t.cwdTried = true
			t.a.Cwd = m.sys.Cwd(pid)
		}
		if c, ok := m.sys.(sysproc.CwdChecker); ok && m.canInspect(p) {
			if foreign, known := c.ForeignCwd(pid); known {
				t.a.ForeignCwd = foreign
			}
		}
		// A foreign process chose its own TMUX value, which need not be a pane of ours.
		t.a.TmuxPane = t.tmuxPane
		if t.a.ForeignCwd {
			t.a.TmuxPane = ""
		}
		if r.Kind == KindMCP {
			if owner := nearest(p.PPID, classify.KindAgent); owner != 0 {
				t.a.ParentID = fmt.Sprintf("p:%d:%d", owner, procs[owner].StartTicks)
			}
		}

		// Resource usage over the whole subtree.
		tree := descendants(pid, children)
		var dTicks uint64
		var rss uint64
		for _, q := range tree {
			qp := procs[q]
			rss += qp.RSSBytes
			if prev, ok := m.prevCPU[qp.Key()]; ok && qp.CPUTicks() >= prev {
				dTicks += qp.CPUTicks() - prev
			}
		}
		t.a.RSS, t.a.Procs = rss, len(tree)
		measured := dt > 0 && !m.lastTick.IsZero()
		if measured {
			t.a.CPU = float64(dTicks) / procfs.ClockTicks / dt * 100
		}
		if usec, outside, ok := m.ownUnitUsage(t, tree, procs); ok && measured {
			// The unit also counts processes that started and exited between passes.
			t.a.CPU = float64(usec)/1e6/dt*100 + float64(outside)/procfs.ClockTicks/dt*100
		}

		// Connections and "new connection" events.
		t.a.Conns = dedupeConns(connsByPID[pid])
		for _, c := range t.a.Conns {
			k := c.Host + "|" + c.Remote
			if !t.seenConns[k] {
				t.seenConns[k] = true
				m.emit(t, "net", "connected to "+c.Host+" ("+c.Remote+")", now, false)
			}
		}

		t.a.Controls = m.controlsFor(p, t)
		if t.a.ForeignCwd {
			// Transcripts are matched by path, and its paths are not ours.
			dropSession(t)
		} else if t.tsKind != "" && m.canInspect(p) {
			withTranscripts = append(withTranscripts, t)
		}
		m.setProcStatus(t, p, now)
	}
	m.pruneScopes()
	m.prevCPU = nextCPU
	m.lastTick = now

	// 4. Transcripts.
	m.resolveSessions(withTranscripts)
	for _, t := range withTranscripts {
		m.pollTranscript(t, now)
		if p := procs[t.a.PID]; p != nil {
			m.setProcStatus(t, p, now)
		}
	}

	// 5. Report agents: attach conns, staleness.
	for _, t := range m.tracked {
		if t.a.Source != "report" {
			continue
		}
		t.a.Conns = dedupeConns(reportConns[t])
		t.a.Unit, t.a.UnitScope, t.unitCgroup, t.frozen = "", "", "", false
		t.unitEligible, t.a.UnitControl = false, false
		if t.a.ExitedAt == nil && now.Sub(t.lastSeen) > m.o.ReportTimeout {
			t.a.Status, t.a.StatusNote = StatusStale, "no heartbeat for "+now.Sub(t.lastSeen).Round(time.Second).String()
		}
		if t.a.PID > 0 {
			if p := procs[t.a.PID]; p != nil && p.StartTicks == t.startTicks {
				tree := descendants(t.a.PID, children)
				var rss uint64
				for _, q := range tree {
					rss += procs[q].RSSBytes
				}
				t.a.RSS, t.a.Procs = rss, len(tree)
				m.setUnit(t, t.a.PID) // before controlsFor, which depends on it
				t.a.Controls = m.controlsFor(p, t)
			} else {
				t.a.Controls = nil
			}
		}
		setReportFrozen(t)
	}

	// 6. Exits and retention.
	for id, t := range m.tracked {
		switch {
		case t.a.Source == "process" && !seen[id] && t.a.ExitedAt == nil:
			x := now
			t.a.ExitedAt, t.a.Status, t.a.StatusNote = &x, StatusExited, ""
			t.a.CPU, t.a.Conns, t.a.Controls, t.tailer = 0, nil, nil, nil
			t.a.UnitMemory, t.a.UnitControl = 0, false
			m.emit(t, "lifecycle", "exited", now, false)
		case t.a.Source == "report" && t.a.ExitedAt == nil && !t.frozen && now.Sub(t.lastSeen) > 15*time.Minute:
			x := now
			t.a.ExitedAt, t.a.Status = &x, StatusExited
		}
		if t.a.ExitedAt != nil && now.Sub(*t.a.ExitedAt) > m.o.ExitedRetention {
			delete(m.tracked, id)
		}
	}

	m.o.Hub.PublishState(m.snapshotLocked(now))
}

// killWouldWedge reports whether SIGKILL must be withheld. A frozen service
// with Restart= that loses its process is left queued for restart but frozen,
// and systemd then refuses to thaw, stop or start it.
func killWouldWedge(unit string, frozen bool) bool {
	return frozen && strings.HasSuffix(unit, ".service")
}

// setUnit records which systemd unit a verified process runs in, and whether the
// cgroup freezer has stopped it. A frozen process still reads as sleeping.
func (m *Monitor) setUnit(t *tracked, pid int) {
	cgroup := m.sys.Cgroup(pid)
	t.a.Unit, t.a.UnitScope, t.unitCgroup = systemd.UnitFromCgroup(cgroup)
	t.frozen = systemd.Frozen(m.o.CgroupRoot, cgroup)
	t.unitEligible = m.eligibleUnit(cgroup)
}

// ownUnitUsage accounts for an agent whose unit holds nothing but the agent and
// its descendants; a unit shared with anything else says nothing about the agent.
// It sets the agent's unit memory and returns the CPU time the unit used since
// the previous pass, plus the ticks used by any descendants outside the unit.
// ok is false when there is no previous reading to compare with.
func (m *Monitor) ownUnitUsage(t *tracked, tree []int, procs map[int]*procfs.Proc) (usec, outside uint64, ok bool) {
	prevCgroup, prevUsec := t.usageCgroup, t.usageUsec
	t.usageCgroup, t.a.UnitMemory = "", 0
	if t.unitCgroup == "" {
		return 0, 0, false
	}
	inTree := make(map[int]bool, len(tree))
	for _, pid := range tree {
		inTree[pid] = true
	}
	inUnit := map[int]bool{}
	for _, pid := range systemd.Members(m.o.CgroupRoot, t.unitCgroup) {
		// A pid missing from the scan started after it, so it cannot be judged yet.
		if procs[pid] != nil && !inTree[pid] {
			return 0, 0, false
		}
		inUnit[pid] = true
	}
	if !inUnit[tree[0]] {
		return 0, 0, false
	}
	t.a.UnitMemory = systemd.Memory(m.o.CgroupRoot, t.unitCgroup)
	now, read := systemd.CPUUsec(m.o.CgroupRoot, t.unitCgroup)
	if !read {
		return 0, 0, false
	}
	t.usageCgroup, t.usageUsec = t.unitCgroup, now
	if prevCgroup != t.unitCgroup || now < prevUsec {
		return 0, 0, false
	}
	for _, pid := range tree {
		p := procs[pid]
		if prev, seen := m.prevCPU[p.Key()]; !inUnit[pid] && seen && p.CPUTicks() >= prev {
			outside += p.CPUTicks() - prev
		}
	}
	return now - prevUsec, outside, true
}

const frozenNote = "frozen by the cgroup freezer"

// setReportFrozen shows a reporting agent whose process is frozen as paused, and
// puts back what it last reported once it is thawed.
func setReportFrozen(t *tracked) {
	shown := t.a.StatusNote == frozenNote
	switch {
	case t.a.ExitedAt != nil:
	case t.frozen:
		if !shown {
			t.thawStatus, t.thawNote = t.a.Status, t.a.StatusNote
		}
		t.a.Status, t.a.StatusNote = StatusPaused, frozenNote
	case shown:
		t.a.Status, t.a.StatusNote = t.thawStatus, t.thawNote
	}
}

func kindLabel(k string) string {
	switch k {
	case KindMCP:
		return "MCP server"
	case KindLLM:
		return "LLM-calling process"
	}
	return "agent"
}

func descendants(root int, children map[int][]int) []int {
	out := []int{root}
	for i := 0; i < len(out); i++ {
		out = append(out, children[out[i]]...)
	}
	return out
}

func dedupeConns(cs []netwatch.Conn) []netwatch.Conn {
	if len(cs) == 0 {
		return nil
	}
	seen := map[string]bool{}
	out := cs[:0:0]
	for _, c := range cs {
		k := c.Local + c.Remote
		if !seen[k] {
			seen[k] = true
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Remote < out[j].Remote })
	return out
}

func (m *Monitor) controlsFor(p *procfs.Proc, t *tracked) []string {
	t.a.UnitControl = false
	if !m.canInspect(p) || p.State == 'Z' || p.PID == 1 {
		return nil
	}
	t.stopped = p.State == 'T' || p.State == 't'
	if t.managed() {
		t.a.UnitControl = true
		return unitControls(t, t.stopped, m.o.CgroupRoot)
	}
	var c []string
	switch {
	case t.frozen:
		// SIGCONT cannot thaw a cgroup, and SIGTERM stays pending in a process
		// that handles it. Only SIGKILL still takes effect, and not safely in a
		// service: see killWouldWedge.
		if !killWouldWedge(t.a.Unit, true) {
			c = append(c, ActKill)
		}
	case p.State == 'T' || p.State == 't':
		c = append(c, ActResume, ActTerminate, ActKill)
	default:
		c = append(c, ActPause, ActTerminate, ActKill)
	}
	if t.a.TmuxPane != "" {
		c = append(c, ActFocus)
	}
	return c
}

// setProcStatus derives status from scheduler state, CPU and transcript.
func (m *Monitor) setProcStatus(t *tracked, p *procfs.Proc, now time.Time) {
	a := &t.a
	if t.frozen && p.State != 'Z' {
		a.Status, a.StatusNote = StatusPaused, frozenNote
		return
	}
	switch p.State {
	case 'T', 't':
		a.Status, a.StatusNote = StatusPaused, "stopped (SIGSTOP)"
		return
	case 'Z':
		a.Status, a.StatusNote = StatusZombie, "zombie; parent has not reaped it"
		return
	}
	busy := a.CPU >= 3
	if a.Session != nil {
		recent := now.Sub(a.Session.LastEventAt) < 15*time.Second
		switch a.Session.LastRole {
		case transcript.RoleAssistantText:
			if busy && recent {
				a.Status, a.StatusNote = StatusActive, "responding"
			} else {
				a.Status, a.StatusNote = StatusWaiting, "waiting for your input"
			}
		case transcript.RoleAssistantTool:
			if busy || recent {
				a.Status, a.StatusNote = StatusActive, "running tool"
			} else {
				a.Status, a.StatusNote = StatusWaiting, "tool pending: approval needed or long-running"
			}
		case transcript.RoleUser, transcript.RoleToolResult:
			if busy || len(a.Conns) > 0 || now.Sub(a.Session.LastEventAt) < 5*time.Minute {
				a.Status, a.StatusNote = StatusActive, "model working"
			} else {
				a.Status, a.StatusNote = StatusIdle, "no transcript activity for "+now.Sub(a.Session.LastEventAt).Round(time.Minute).String()
			}
		default:
			a.Status, a.StatusNote = StatusIdle, "new session"
		}
		return
	}
	switch {
	case busy:
		a.Status, a.StatusNote = StatusActive, fmt.Sprintf("%.0f%% CPU", a.CPU)
	case len(a.Conns) > 0:
		a.Status, a.StatusNote = StatusActive, fmt.Sprintf("%d open model connection(s)", len(a.Conns))
	default:
		a.Status, a.StatusNote = StatusIdle, ""
		if t.tsKind != "" && t.sidPending {
			a.StatusNote = "new session (no transcript yet)"
		}
	}
}

// dropSession detaches a transcript and everything taken from it.
func dropSession(t *tracked) {
	t.sidPending = false
	if t.tailer == nil && t.a.Session == nil {
		return
	}
	t.tailer, t.a.Session = nil, nil
	t.a.Model, t.a.Usage, t.a.CostUSD, t.a.Unpriced = "", pricing.Usage{}, 0, false
	t.a.LastActivity = time.Time{}
}

// resolveSessions ties transcripts to processes: strong matches (open fd,
// argv) first, then the newest unclaimed file for the same cwd, assigned to
// the most recently started process first.
func (m *Monitor) resolveSessions(ts []*tracked) {
	claimed := map[string]bool{}
	var heur []*tracked
	for _, t := range ts {
		path, match, pending := m.strongMatch(t)
		t.sidPending = pending
		switch {
		case path != "":
			claimed[path] = true
			m.attach(t, path, match)
		case pending:
			t.tailer, t.a.Session = nil, nil
		default:
			heur = append(heur, t)
		}
	}
	sort.Slice(heur, func(i, j int) bool { return heur[i].a.StartedAt.After(heur[j].a.StartedAt) })
	for _, t := range heur {
		var cands []transcript.FileInfo
		switch t.tsKind {
		case "claude":
			cands = transcript.ClaudeCandidates(transcript.ClaudeConfigDir(t.env, m.o.Home), t.a.Cwd)
		case "codex":
			cands = m.codexIdx.Candidates(transcript.CodexHome(t.env, m.o.Home), t.a.Cwd, t.a.StartedAt)
		}
		chosen := ""
		for _, c := range cands {
			if !claimed[c.Path] && !c.ModTime.Before(t.a.StartedAt.Add(-time.Minute)) {
				chosen = c.Path
				break
			}
		}
		if chosen == "" {
			continue // nothing written since this process started
		}
		claimed[chosen] = true
		m.attach(t, chosen, transcript.MatchHeuristic)
	}
}

func (m *Monitor) strongMatch(t *tracked) (path, match string, pending bool) {
	switch t.tsKind {
	case "claude":
		cfg := transcript.ClaudeConfigDir(t.env, m.o.Home)
		sid, how := transcript.ClaudeSessionFromFDs(m.sys.OpenFiles(t.a.PID)), transcript.MatchFD
		if sid == "" {
			sid, how = transcript.ClaudeSessionFromArgs(t.argv), transcript.MatchArgv
		}
		if sid == "" {
			return "", "", false
		}
		if p := transcript.ClaudeTranscript(cfg, t.a.Cwd, sid); p != "" {
			return p, how, false
		}
		return "", "", how == transcript.MatchFD
	case "codex":
		if p := transcript.CodexFromFDs(m.sys.OpenFiles(t.a.PID)); p != "" {
			return p, transcript.MatchFD, false
		}
	}
	return "", "", false
}

func (m *Monitor) attach(t *tracked, path, match string) {
	if t.tailer != nil && t.tailer.Path() == path {
		return
	}
	switch t.tsKind {
	case "claude":
		t.tailer = transcript.NewClaude(path, transcript.SessionIDFromPath(path), match, m.o.Prices)
		if slices.Contains(t.argv, "--fork-session") {
			// A fork's transcript begins with a copy of the original conversation.
			// The slack covers boot time being known only to the second.
			t.tailer.SkipUsageBefore(t.a.StartedAt.Add(-2 * time.Second))
		}
	case "codex":
		t.tailer = transcript.NewCodex(path, match, m.o.Prices)
	default:
		return
	}
	m.emit(t, "lifecycle", "session "+transcript.SessionIDFromPath(path)+" attached ("+match+")", time.Now(), false)
}

func (m *Monitor) pollTranscript(t *tracked, now time.Time) {
	if t.tailer == nil {
		return
	}
	evs, err := t.tailer.Poll(8 << 20)
	if err != nil {
		m.o.Log.Debug("transcript poll", "path", t.tailer.Path(), "err", err)
		t.tailer, t.a.Session = nil, nil
		return
	}
	for _, e := range evs {
		m.emit(t, e.Type, e.Summary, e.Time, e.Sub)
	}
	s := t.tailer.Session()
	t.a.Session = &s
	t.a.Model, t.a.Usage, t.a.CostUSD, t.a.Unpriced = s.Model, s.Usage, s.CostUSD, s.Unpriced
	t.a.LastActivity = s.LastEventAt
	_ = now
}

func (m *Monitor) snapshotLocked(now time.Time) *State {
	st := &State{GeneratedAt: now, Agents: make([]Agent, 0, len(m.tracked))}
	if m.notice != "" {
		st.Warnings = append(st.Warnings, m.notice)
	}
	st.Warnings = append(st.Warnings, m.warnings...)
	if m.sandboxErr != "" {
		st.Warnings = append(st.Warnings, m.sandboxErr)
	}
	st.Sandboxes = m.sandboxStatesLocked()
	for _, t := range m.tracked {
		a := t.a
		a.Conns = append([]netwatch.Conn(nil), a.Conns...)
		a.Controls = append([]string(nil), a.Controls...)
		if a.Session != nil {
			s := *a.Session
			a.Session = &s
		}
		if a.Meta != nil {
			mm := make(map[string]string, len(a.Meta))
			for k, v := range a.Meta {
				mm[k] = v
			}
			a.Meta = mm
		}
		st.Agents = append(st.Agents, a)
		if a.ExitedAt != nil {
			continue
		}
		switch a.Kind {
		case KindAgent:
			st.Totals.Agents++
		case KindMCP:
			st.Totals.MCP++
		case KindLLM:
			st.Totals.LLM++
		case KindPlatform:
			st.Totals.Platform++
		}
		if a.Kind != KindMCP {
			switch a.Status {
			case StatusActive:
				st.Totals.Active++
			case StatusWaiting:
				st.Totals.Waiting++
			}
		}
	}
	for _, a := range st.Agents { // cost includes exited agents still on screen
		st.Totals.Tokens += a.Usage.Total()
		st.Totals.CostUSD += a.CostUSD
		st.Totals.Unpriced = st.Totals.Unpriced || a.Unpriced
	}
	order := map[string]int{KindAgent: 0, KindPlatform: 1, KindLLM: 2, KindMCP: 3}
	sort.Slice(st.Agents, func(i, j int) bool {
		a, b := st.Agents[i], st.Agents[j]
		if (a.ExitedAt == nil) != (b.ExitedAt == nil) {
			return a.ExitedAt == nil
		}
		if order[a.Kind] != order[b.Kind] {
			return order[a.Kind] < order[b.Kind]
		}
		if !a.StartedAt.Equal(b.StartedAt) {
			return a.StartedAt.After(b.StartedAt)
		}
		return a.ID < b.ID
	})
	return st
}

// ErrNotFound / ErrNotAllowed are returned by Control.
var (
	ErrNotFound   = errors.New("agent not found")
	ErrNotAllowed = errors.New("action not allowed for this agent")
)

// Control performs an action on a process-backed agent.
func (m *Monitor) Control(id, action string, tree bool) error {
	m.mu.Lock()
	t := m.tracked[id]
	if t == nil {
		m.mu.Unlock()
		return ErrNotFound
	}
	allowed := false
	for _, c := range t.a.Controls {
		allowed = allowed || c == action
	}
	pid, start, env, name := t.a.PID, t.startTicks, t.env, t.a.Name
	unit := ""
	if t.a.UnitControl && action != ActFocus {
		unit = t.a.Unit
	}
	m.mu.Unlock()
	if !allowed || pid <= 1 || pid == m.selfPID {
		return ErrNotAllowed
	}

	if unit != "" {
		err := m.controlUnit(action, unit, pid, start)
		return m.controlled(id, name, action+" (unit "+unit+")", err)
	}

	// The unit may have been frozen since the last pass.
	if action == ActKill {
		cgroup := m.sys.Cgroup(pid)
		unit, _, _ := systemd.UnitFromCgroup(cgroup)
		if killWouldWedge(unit, systemd.Frozen(m.o.CgroupRoot, cgroup)) {
			return ErrNotAllowed
		}
	}

	var err error
	switch action {
	case ActPause:
		err = control.SignalTree(m.sys, pid, start, sigStop, true, false, ownTree)
	case ActResume:
		err = control.SignalTree(m.sys, pid, start, sigCont, true, true, ownTree)
	case ActTerminate:
		err = control.SignalTree(m.sys, pid, start, syscall.SIGTERM, tree, false, ownTree)
	case ActKill:
		err = control.SignalTree(m.sys, pid, start, syscall.SIGKILL, tree, false, ownTree)
	case ActFocus:
		err = control.FocusTmux(env)
	default:
		return ErrNotAllowed
	}
	summary := action
	if tree && (action == ActTerminate || action == ActKill) {
		summary += " (process tree)"
	}
	return m.controlled(id, name, summary, err)
}

// ownTree excludes from an agent's tree what runs independently of it.
func ownTree(p *procfs.Proc) bool { return !classify.IsClaudeDaemon(p.Cmdline) }

// controlled records the outcome of a control action.
func (m *Monitor) controlled(id, name, summary string, err error) error {
	if err != nil {
		summary += " failed: " + err.Error()
	}
	m.o.Hub.Emit(Event{AgentID: id, AgentName: name, Type: "control", Summary: summary})
	m.Kick()
	return err
}

var (
	secretFlag   = regexp.MustCompile(`(?i)^--?[\w.-]*(key|token|secret|passw(or)?d|credential|auth)[\w.-]*$`)
	secretFlagEq = regexp.MustCompile(`(?i)^(--?[\w.-]*(?:key|token|secret|passw(?:or)?d|credential|auth)[\w.-]*=).+$`)
	secretEnv    = regexp.MustCompile(`^([A-Z0-9_]*(?:KEY|TOKEN|SECRET|PASSWORD|CREDENTIALS?)[A-Z0-9_]*=).+$`)
	bearerish    = regexp.MustCompile(`(?i)^(sk-|sk_|xox[bap]-|ghp_|gho_|github_pat_|AKIA)[A-Za-z0-9_\-]{8,}`)
	authValue    = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=\-]{8,}`)
	urlUserinfo  = regexp.MustCompile(`(?i)(\b[a-z][a-z0-9+.\-]*://[^/\s:@]*):[^/\s@]+@`)
)

// RedactArgs joins argv for display with credential-looking values masked.
func RedactArgs(argv []string) string {
	out := make([]string, len(argv))
	redactNext := false
	for i, a := range argv {
		switch {
		case redactNext:
			out[i], redactNext = "[REDACTED]", false
			continue
		case secretFlagEq.MatchString(a):
			out[i] = secretFlagEq.ReplaceAllString(a, "${1}[REDACTED]")
		case secretEnv.MatchString(a):
			out[i] = secretEnv.ReplaceAllString(a, "${1}[REDACTED]")
		case bearerish.MatchString(a):
			out[i] = "[REDACTED]"
		case authValue.MatchString(a) || urlUserinfo.MatchString(a):
			out[i] = authValue.ReplaceAllString(a, "${1} [REDACTED]")
			out[i] = urlUserinfo.ReplaceAllString(out[i], "${1}:[REDACTED]@")
		case secretFlag.MatchString(a):
			out[i], redactNext = a, true
		default:
			out[i] = a
		}
	}
	s := strings.Join(out, " ")
	if len(s) > 2000 {
		s = clip(s, 2000)
	}
	return s
}
