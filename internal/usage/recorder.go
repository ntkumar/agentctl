package usage

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/ntkumar/agentctl/internal/pricing"
)

// Agents that report over the API have no transcript, and each report carries a
// running total rather than per-request figures. A Recorder turns successive
// totals into increases and keeps them in a JSONL file, which is both the history
// and the state needed to carry on correctly after a restart. Only the time,
// agent id, run, model, token counts and cost are stored: no events or metadata.

// Sample is one report, reduced to what usage history needs.
type Sample struct {
	ID string
	// Run identifies one execution of the agent (its process id and start time) so
	// that a restarted agent's totals are counted from zero. Empty when unknown, in
	// which case only a total going down reveals a restart.
	Run   string
	Model string
	Usage *pricing.Usage // running total; nil when the report did not carry one
	Cost  *float64       // running total in USD; nil when the agent leaves pricing to us
	At    time.Time
}

// slot is the time resolution kept after compaction. Every time zone offset is a
// multiple of 15 minutes, so day boundaries stay exact in any of them.
const slot = 15 * time.Minute

// compactFloor is the smallest file size at which a running daemon compacts.
const compactFloor = 1 << 20

type bucketKey struct {
	at        int64 // unix seconds, truncated to slot
	id, model string
}

type amount struct {
	usage    pricing.Usage
	cost     float64
	unpriced int64
}

type runKey struct{ id, run string }

// runState is the last total seen for one run.
type runState struct {
	Total    pricing.Usage `json:"total"`
	Reported *float64      `json:"reported,omitempty"` // last cost_usd the agent sent
	Spent    float64       `json:"spent"`              // cost recorded for this run so far
	Seen     time.Time     `json:"seen"`               // when this run last reported
}

// runExpiry is how long a superseded run is remembered. Without a limit, an agent
// that restarts often would grow the file for ever.
const runExpiry = 30 * 24 * time.Hour

// line is one JSONL record: an increase (D), the state after it (S), or both.
type line struct {
	At       time.Time      `json:"t"`
	ID       string         `json:"id"`
	Run      string         `json:"run,omitempty"`
	Model    string         `json:"model,omitempty"`
	D        *pricing.Usage `json:"d,omitempty"`
	Cost     float64        `json:"cost,omitempty"`
	Unpriced int64          `json:"unpriced,omitempty"`
	S        *runState      `json:"s,omitempty"`
}

// Recorder is safe for concurrent use.
type Recorder struct {
	path   string
	prices *pricing.Table
	log    *slog.Logger

	mu        sync.Mutex
	buckets   map[bucketKey]*amount
	runs      map[runKey]*runState
	lastRun   map[string]string // id -> most recently updated run
	size      int64             // current file size
	compacted int64             // size right after the last compaction
	failing   bool              // the last save failed; warn once, not on every heartbeat
}

// OpenRecorder loads path (which need not exist yet) and compacts it.
func OpenRecorder(path string, prices *pricing.Table, log *slog.Logger) (*Recorder, error) {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if prices == nil {
		prices = pricing.NewTable(nil)
	}
	r := &Recorder{path: path, prices: prices, log: log,
		buckets: map[bucketKey]*amount{}, runs: map[runKey]*runState{}, lastRun: map[string]string{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	bad := 0
	for sc.Scan() {
		var l line
		if json.Unmarshal(sc.Bytes(), &l) != nil || l.ID == "" {
			bad++ // typically a line cut short by a crash
			continue
		}
		r.apply(l)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if bad > 0 {
		log.Warn("usage history: skipped unreadable lines", "path", path, "lines", bad)
	}
	// Rewriting also removes a partial last line, which would otherwise corrupt the next append.
	if err := r.compact(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *Recorder) apply(l line) {
	if l.D != nil || l.Cost != 0 {
		k := bucketKey{l.At.Truncate(slot).Unix(), l.ID, l.Model}
		a := r.buckets[k]
		if a == nil {
			a = &amount{}
			r.buckets[k] = a
		}
		if l.D != nil {
			a.usage.Add(*l.D)
		}
		a.cost += l.Cost
		a.unpriced += l.Unpriced
	}
	if l.S != nil {
		s := *l.S
		r.runs[runKey{l.ID, l.Run}] = &s
		r.lastRun[l.ID] = l.Run
	}
}

// previous finds the state this sample continues, if any. A run that could not be
// identified (in this sample or earlier) continues the agent's latest state.
func (r *Recorder) previous(id, run string) (runState, string) {
	if s := r.runs[runKey{id, run}]; s != nil && run != "" {
		return *s, run
	}
	if run == "" {
		last := r.lastRun[id]
		if s := r.runs[runKey{id, last}]; s != nil {
			return *s, last
		}
		return runState{}, ""
	}
	if s := r.runs[runKey{id, ""}]; s != nil && r.lastRun[id] == "" {
		return *s, run
	}
	return runState{}, run // a new run starts from zero
}

func lower(a, b pricing.Usage) bool {
	return a.Input < b.Input || a.Output < b.Output || a.CacheRead < b.CacheRead ||
		a.CacheWrite5m < b.CacheWrite5m || a.CacheWrite1h < b.CacheWrite1h
}

// Record adds what s contains beyond the previous total of the same run. A report
// that adds nothing is not written.
func (r *Recorder) Record(s Sample) {
	if s.ID == "" || (s.Usage == nil && s.Cost == nil) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	prev, run := r.previous(s.ID, s.Run)

	reset := (s.Usage != nil && lower(*s.Usage, prev.Total)) ||
		(s.Cost != nil && prev.Reported != nil && *s.Cost < *prev.Reported)
	if reset {
		prev = runState{}
	}
	next := prev
	var delta pricing.Usage
	if s.Usage != nil {
		delta = s.Usage.Sub(prev.Total)
		next.Total = *s.Usage
	}
	var cost float64
	var unpriced int64
	switch {
	case s.Cost != nil:
		// Against what was already recorded, so that an agent which starts sending
		// cost_usd partway through is not charged twice for the earlier tokens.
		cost = max(0, *s.Cost-prev.Spent)
		c := *s.Cost
		next.Reported = &c
	case prev.Reported != nil:
		// The agent prices itself; this report simply did not repeat the figure.
	case delta.Total() > 0:
		if c, ok := r.prices.Cost(s.Model, delta); ok {
			cost = c
		} else {
			unpriced = delta.Total()
		}
	}
	next.Spent = prev.Spent + cost
	next.Seen = s.At.UTC()

	changed := delta != (pricing.Usage{}) || cost > 0
	if !changed && !reset {
		r.runs[runKey{s.ID, run}] = &next
		r.lastRun[s.ID] = run
		return
	}
	l := line{At: s.At.UTC(), ID: s.ID, Run: run, Model: s.Model, Cost: cost, Unpriced: unpriced, S: &next}
	if delta != (pricing.Usage{}) {
		l.D = &delta
	}
	r.apply(l)
	if err := r.append(l); err != nil {
		if !r.failing {
			r.log.Warn("usage history: cannot save reports", "path", r.path, "err", err)
		}
		r.failing = true
		return
	}
	r.failing = false
	if r.size > compactFloor && r.size > 2*r.compacted {
		if err := r.compact(); err != nil {
			r.log.Warn("usage history: compaction failed", "path", r.path, "err", err)
		}
	}
}

func (r *Recorder) append(l line) error {
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(r.path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(r.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	n, err := f.Write(append(b, '\n'))
	r.size += int64(n)
	return errors.Join(err, f.Close())
}

// compact rewrites the file from memory: one line per (slot, agent, model) and one
// per run state. The replacement is atomic.
func (r *Recorder) compact() error {
	keys := make([]bucketKey, 0, len(r.buckets))
	for k := range r.buckets {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.at != b.at {
			return a.at < b.at
		}
		if a.id != b.id {
			return a.id < b.id
		}
		return a.model < b.model
	})
	// An agent's latest run is kept however old it is.
	cut := time.Now().Add(-runExpiry)
	for k, s := range r.runs {
		if r.lastRun[k.id] != k.run && s.Seen.Before(cut) {
			delete(r.runs, k)
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, k := range keys {
		a := r.buckets[k]
		u := a.usage
		if err := enc.Encode(line{At: time.Unix(k.at, 0).UTC(), ID: k.id, Model: k.model, D: &u, Cost: a.cost, Unpriced: a.unpriced}); err != nil {
			return err
		}
	}
	runs := make([]runKey, 0, len(r.runs))
	for k := range r.runs {
		runs = append(runs, k)
	}
	// Each agent's latest run goes last, so reloading restores lastRun.
	sort.Slice(runs, func(i, j int) bool {
		a, b := runs[i], runs[j]
		if a.id != b.id {
			return a.id < b.id
		}
		al, bl := r.lastRun[a.id] == a.run, r.lastRun[b.id] == b.run
		if al != bl {
			return bl
		}
		return a.run < b.run
	})
	for _, k := range runs {
		if err := enc.Encode(line{ID: k.id, Run: k.run, S: r.runs[k]}); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(r.path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(r.path), ".usage-*.tmp") // created 0600
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // no-op after a successful rename
	_, werr := tmp.Write(buf.Bytes())
	if err := errors.Join(werr, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), r.path); err != nil {
		return err
	}
	r.size, r.compacted = int64(buf.Len()), int64(buf.Len())
	return nil
}

// rows aggregates the recorded increases by local day and model, and by hour too
// when hourly is set.
func (r *Recorder) rows(loc *time.Location, hourly bool) []Row {
	r.mu.Lock()
	defer r.mu.Unlock()
	acc := map[rowKey]*Row{}
	for k, a := range r.buckets {
		model := pricing.Normalize(k.model)
		if model == "" {
			model = "unknown"
		}
		at := time.Unix(k.at, 0)
		rk := rowKey{date: at.In(loc).Format("2006-01-02"), source: "report", model: model}
		if hourly {
			rk.hour = hourKey(at, loc)
		}
		row := acc[rk]
		if row == nil {
			row = &Row{Date: rk.date, Hour: rk.hour, Source: rk.source, Model: rk.model}
			acc[rk] = row
		}
		row.Usage.Add(a.usage)
		row.CostUSD += a.cost
		row.UnpricedTokens += a.unpriced
	}
	out := make([]Row, 0, len(acc))
	for _, row := range acc {
		out = append(out, *row)
	}
	return out
}
