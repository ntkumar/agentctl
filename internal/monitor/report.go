package monitor

import (
	"errors"
	"fmt"
	"regexp"
	"time"
	"unicode/utf8"

	"github.com/ntkumar/agentctl/internal/pricing"
)

// Report is a heartbeat from a self-reporting agent (e.g. a platform worker).
// Usage is cumulative for the agent's lifetime; send the running total.
type Report struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	Status     string            `json:"status"` // active | waiting | idle | error
	StatusNote string            `json:"status_note"`
	PID        int               `json:"pid"`
	Model      string            `json:"model"`
	Cwd        string            `json:"cwd"`
	Usage      *ReportUsage      `json:"usage"`
	CostUSD    *float64          `json:"cost_usd"` // overrides computed cost
	Meta       map[string]string `json:"meta"`
	Events     []ReportEvent     `json:"events"`
	Done       bool              `json:"done"` // agent finished; keep for retention then drop
}

// ReportUsage is cumulative token usage.
type ReportUsage struct {
	Input        int64 `json:"input_tokens"`
	Output       int64 `json:"output_tokens"`
	CacheRead    int64 `json:"cache_read_tokens"`
	CacheWrite5m int64 `json:"cache_write_5m_tokens"`
	CacheWrite1h int64 `json:"cache_write_1h_tokens"`
}

// ReportEvent is an activity item.
type ReportEvent struct {
	Time    time.Time `json:"time"`
	Type    string    `json:"type"` // tool | message | error | prompt | (free-form)
	Summary string    `json:"summary"`
}

var (
	reportID   = regexp.MustCompile(`^[A-Za-z0-9._:\-]{1,128}$`)
	eventType  = regexp.MustCompile(`^[a-z_]{1,24}$`)
	validState = map[string]bool{StatusActive: true, StatusWaiting: true, StatusIdle: true, StatusError: true, "": true}
)

// ErrInvalidReport wraps validation failures.
var ErrInvalidReport = errors.New("invalid report")

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

func (r *Report) validate() error {
	bad := func(f string, a ...any) error { return fmt.Errorf("%w: %s", ErrInvalidReport, fmt.Sprintf(f, a...)) }
	switch {
	case !reportID.MatchString(r.ID):
		return bad("id must match %s", reportID)
	case !validState[r.Status]:
		return bad("status must be one of active, waiting, idle, error")
	case r.PID < 0:
		return bad("pid must be >= 0")
	case len(r.Meta) > 32:
		return bad("at most 32 meta entries")
	case len(r.Events) > 100:
		return bad("at most 100 events per report")
	case r.CostUSD != nil && *r.CostUSD < 0:
		return bad("cost_usd must be >= 0")
	}
	if u := r.Usage; u != nil && (u.Input < 0 || u.Output < 0 || u.CacheRead < 0 || u.CacheWrite5m < 0 || u.CacheWrite1h < 0) {
		return bad("usage values must be >= 0")
	}
	for _, e := range r.Events {
		if e.Type != "" && !eventType.MatchString(e.Type) {
			return bad("event type %q must match %s", e.Type, eventType)
		}
	}
	return nil
}

// ReportSample is what usage history needs from one report.
type ReportSample struct {
	ID    string
	Run   string // process id and start time; empty when the report has no usable pid
	Model string
	Usage *pricing.Usage // running total, nil if the report carried none
	Cost  *float64       // running total, nil if the agent did not price itself
	At    time.Time
}

// Ingest applies a heartbeat. It is the only way platform agents appear.
func (m *Monitor) Ingest(r Report) error {
	if err := r.validate(); err != nil {
		return err
	}
	// Totals must reach OnReport in the order applied: an older one arriving after a
	// newer one would look like a restarted counter.
	m.ingestMu.Lock()
	defer m.ingestMu.Unlock()
	sample := m.applyReport(r)
	if m.o.OnReport != nil {
		m.o.OnReport(sample)
	}
	return nil
}

// applyReport updates the live view from a validated report.
func (m *Monitor) applyReport(r Report) ReportSample {
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	id := "r:" + r.ID
	t := m.tracked[id]
	if t == nil {
		t = &tracked{a: Agent{ID: id, Source: "report", Kind: KindPlatform, StartedAt: now}, seenConns: map[string]bool{}}
		m.tracked[id] = t
		m.emit(t, "lifecycle", "registered", now, false)
	}
	a := &t.a
	t.lastSeen = now
	a.Name = clip(r.Name, 120)
	if a.Name == "" {
		a.Name = r.ID
	}
	a.Status, a.StatusNote = r.Status, clip(r.StatusNote, 200)
	if a.Status == "" {
		a.Status = StatusActive
	}
	a.ExitedAt = nil
	if r.Model != "" {
		a.Model = clip(r.Model, 120)
	}
	if r.Cwd != "" {
		a.Cwd = clip(r.Cwd, 1024)
	}
	if r.PID != a.PID {
		a.PID, t.startTicks, a.Controls = 0, 0, nil
		if r.PID > 0 {
			if st, err := m.sys.StartTicks(r.PID); err == nil {
				a.PID, t.startTicks = r.PID, st
				a.StartedAt = m.startTime(st)
			}
		}
	}
	if len(r.Meta) > 0 {
		a.Meta = make(map[string]string, len(r.Meta))
		for k, v := range r.Meta {
			a.Meta[clip(k, 64)] = clip(v, 256)
		}
	}
	if u := r.Usage; u != nil {
		a.Usage = pricing.Usage{Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheWrite5m: u.CacheWrite5m, CacheWrite1h: u.CacheWrite1h}
	}
	switch {
	case r.CostUSD != nil:
		a.CostUSD, a.Unpriced = *r.CostUSD, false
	case a.Model != "":
		// Cumulative usage priced at one model's rate: exact only if the
		// agent uses a single model; send cost_usd otherwise.
		c, ok := m.o.Prices.Cost(a.Model, a.Usage)
		a.CostUSD, a.Unpriced = c, !ok && a.Usage.Total() > 0
	default:
		a.Unpriced = a.Usage.Total() > 0
	}
	for _, e := range r.Events {
		typ := e.Type
		if typ == "" {
			typ = "report"
		}
		at := e.Time
		if at.IsZero() || at.After(now.Add(time.Minute)) {
			at = now
		}
		a.LastActivity = at
		m.emit(t, typ, clip(e.Summary, 300), at, false)
	}
	if r.Done {
		x := now
		a.ExitedAt, a.Status = &x, StatusExited
		m.emit(t, "lifecycle", "done", now, false)
	}

	s := ReportSample{ID: r.ID, Model: a.Model, At: now}
	if a.PID > 0 {
		s.Run = fmt.Sprintf("%d:%d", a.PID, t.startTicks)
	}
	if r.Usage != nil {
		u := a.Usage
		s.Usage = &u
	}
	if r.CostUSD != nil {
		c := *r.CostUSD
		s.Cost = &c
	}
	return s
}
