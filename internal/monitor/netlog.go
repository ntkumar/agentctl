package monitor

// Network decisions from sandbox logs. One follower runs per Ready sandbox. The
// events belong to the sandbox, not to a process: the ids in the logs are the
// sandbox's own. Everything is kept in memory only.

import (
	"context"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/ntkumar/agentctl/internal/openshell"
)

const (
	maxStreams   = 32
	netPerMinute = 20  // feed events per sandbox, so one cannot push out everyone's history
	netKeys      = 500 // distinct decisions remembered per sandbox
	netRecent    = 256 // lines remembered to recognise a replay; well over the backlog
	streamMin    = 2 * time.Second
	streamMax    = time.Minute
)

// LogFollower streams one sandbox's log lines until it fails or ctx ends.
type LogFollower interface {
	Follow(ctx context.Context, name string, line func(string)) error
}

// SandboxState is a listed sandbox and what its log has shown since the daemon
// started.
type SandboxState struct {
	openshell.Sandbox
	Allowed      int        `json:"net_allowed,omitempty"`
	Denied       int        `json:"net_denied,omitempty"`
	LastDenied   string     `json:"last_denied,omitempty"`
	LastDeniedAt *time.Time `json:"last_denied_at,omitempty"`
}

// sandboxNet is what is remembered about one sandbox. Guarded by Monitor.mu.
type sandboxNet struct {
	cancel context.CancelFunc // nil when no follower is running

	// Each connection replays recent lines; these recognise them. A cut-off by
	// time would let one line dated in the future hide everything after it.
	recent recentEvents

	announced   map[string]bool
	window      time.Time
	inWindow    int
	allowed     int
	denied      int
	lastDenied  string
	lastDeniedT time.Time
}

// recentEvents is the last netRecent events seen, oldest replaced first.
type recentEvents struct {
	set  map[openshell.NetEvent]bool
	ring [netRecent]openshell.NetEvent
	next int
}

// add reports whether e is not among them, and remembers it.
func (r *recentEvents) add(e openshell.NetEvent) bool {
	if r.set[e] {
		return false
	}
	if r.set == nil {
		r.set = map[openshell.NetEvent]bool{}
	}
	delete(r.set, r.ring[r.next])
	r.ring[r.next], r.set[e] = e, true
	r.next = (r.next + 1) % netRecent
	return true
}

// followSandboxes starts and stops followers to match the list. listed is false
// when listing failed: followers stop, but what is known is kept. Requires m.mu.
func (m *Monitor) followSandboxes(ctx context.Context, list []openshell.Sandbox, listed bool) {
	if m.o.SandboxLogs == nil {
		return
	}
	ready := map[string]string{} // id -> name
	present := map[string]bool{}
	running := 0
	for _, s := range list {
		present[s.ID] = true
		if s.ID != "" && s.Phase == "Ready" {
			ready[s.ID] = s.Name
		}
	}
	for id, n := range m.netlog {
		if _, ok := ready[id]; !ok && n.cancel != nil {
			n.cancel()
			n.cancel = nil
		}
		if listed && !present[id] {
			delete(m.netlog, id)
		} else if n.cancel != nil {
			running++
		}
	}
	for _, s := range list { // in list order, so the same ones are chosen each time
		if _, ok := ready[s.ID]; !ok {
			continue
		}
		n := m.netlog[s.ID]
		if n == nil {
			n = &sandboxNet{announced: map[string]bool{}}
			m.netlog[s.ID] = n
		}
		if n.cancel != nil {
			continue
		}
		if running >= maxStreams {
			if !m.streamsFull {
				m.o.Log.Warn("too many sandboxes: not following every log", "limit", maxStreams)
				m.streamsFull = true
			}
			break
		}
		running++
		sctx, cancel := context.WithCancel(ctx)
		n.cancel = cancel
		m.streams.Add(1)
		go m.follow(sctx, n, s.ID, s.Name)
	}
}

// follow keeps one log stream open, reconnecting with a growing delay.
func (m *Monitor) follow(ctx context.Context, n *sandboxNet, id, name string) {
	defer m.streams.Done()
	delay, warned := m.streamDelay, false
	for ctx.Err() == nil {
		started := time.Now()
		err := m.o.SandboxLogs.Follow(ctx, name, func(line string) {
			if e, ok := openshell.ParseNetEvent(line); ok {
				m.netEvent(ctx, n, id, name, e)
			}
		})
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > streamMax {
			delay = m.streamDelay
		}
		if !warned {
			m.o.Log.Warn("sandbox log stream stopped; retrying", "sandbox", name, "err", err)
			warned = true
		}
		select {
		case <-ctx.Done():
		case <-time.After(delay + rand.N(delay/2+1)): // not all at once after a gateway restart
		}
		delay = min(delay*2, streamMax)
	}
}

// netEvent counts one decision and, if it is new, adds it to the feed.
func (m *Monitor) netEvent(ctx context.Context, n *sandboxNet, id, name string, e openshell.NetEvent) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ctx.Err() != nil || !n.recent.add(e) {
		return
	}
	now := time.Now()
	if e.At.After(now.Add(time.Minute)) {
		e.At = now // the time is the log's word; do not show one from the future
	}

	text := e.String()
	if e.Allowed {
		n.allowed++
	} else {
		n.denied++
		n.lastDenied, n.lastDeniedT = text, e.At
	}
	if n.announced[text] {
		return
	}
	if now.Sub(n.window) >= time.Minute {
		n.window, n.inWindow = now, 0
	}
	n.inWindow++
	ev := Event{Time: e.At, AgentID: "sandbox:" + id, AgentName: name, Type: "net", Summary: text}
	switch {
	case n.inWindow <= netPerMinute:
		if len(n.announced) >= netKeys {
			clear(n.announced)
		}
		n.announced[text] = true
	case n.inWindow == netPerMinute+1:
		ev.Time, ev.Summary = now, fmt.Sprintf("more than %d new connections in a minute; the rest are only counted", netPerMinute)
	default:
		return
	}
	m.o.Hub.Emit(ev)
}

// sandboxStatesLocked joins the list with what the logs have shown.
func (m *Monitor) sandboxStatesLocked() []SandboxState {
	var out []SandboxState
	for _, s := range m.sandboxes {
		st := SandboxState{Sandbox: s}
		if n := m.netlog[s.ID]; n != nil {
			st.Allowed, st.Denied, st.LastDenied = n.allowed, n.denied, n.lastDenied
			if n.denied > 0 {
				at := n.lastDeniedT
				st.LastDeniedAt = &at
			}
		}
		out = append(out, st)
	}
	return out
}
