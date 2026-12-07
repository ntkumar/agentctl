// Package usage reports token usage and cost over time (per day, rolled up to
// weeks and months by the dashboard). For Claude Code and Codex CLI it reads the
// transcripts they already keep on disk, so it records nothing for them and works
// retroactively. Agents that report over the API have no transcript: a Recorder
// saves what their reports add, from the time it is switched on.
package usage

import (
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ntkumar/agentctl/internal/pricing"
	"github.com/ntkumar/agentctl/internal/transcript"
)

// Row is the usage of one model from one source on one local calendar day.
type Row struct {
	Date           string        `json:"date"`   // YYYY-MM-DD in the daemon's time zone
	Source         string        `json:"source"` // claude | codex | report (which has no request count)
	Model          string        `json:"model"`
	Requests       int           `json:"requests"`
	Usage          pricing.Usage `json:"usage"`
	CostUSD        float64       `json:"cost_usd"`
	UnpricedTokens int64         `json:"unpriced_tokens,omitempty"` // tokens with no price entry; not in CostUSD
}

// Report is the result of the last completed scan.
type Report struct {
	GeneratedAt time.Time `json:"generated_at"`
	Scanning    bool      `json:"scanning"` // true until the first scan has finished
	Files       int       `json:"files"`
	ScanMS      int64     `json:"scan_ms"`
	TZ          string    `json:"tz"`
	From        string    `json:"from,omitempty"` // first and last day with data, or the requested window
	To          string    `json:"to,omitempty"`
	Rows        []Row     `json:"rows"`
}

// Options configures a Tracker.
type Options struct {
	Home      string // user home directory
	Prices    *pricing.Table
	Loc       *time.Location // calendar for day boundaries; default time.Local
	MaxAge    time.Duration  // rescan at most this often; default 30s
	Log       *slog.Logger
	Getenv    func(string) string // default os.Getenv; injectable for tests
	Now       func() time.Time    // default time.Now
	ExtraDirs []string            // additional Claude config dirs (tests, future config)
	Reports   *Recorder           // usage of agents that report over the API; may be nil
}

// Tracker scans lazily in the background and serves the last completed result.
type Tracker struct {
	o Options

	mu      sync.Mutex
	files   map[string]*fileEntry
	rows    []Row // all days, sorted by date then source then model
	nfiles  int
	scanMS  int64
	done    time.Time // when the last scan finished
	running bool
}

type fileEntry struct {
	size   int64
	mod    time.Time
	format string
	obs    []transcript.Obs    // claude
	recs   []transcript.Record // codex
}

// New returns a Tracker. It does no I/O until the first Snapshot or Scan.
func New(o Options) *Tracker {
	if o.Loc == nil {
		o.Loc = time.Local
	}
	if o.MaxAge <= 0 {
		o.MaxAge = 30 * time.Second
	}
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if o.Prices == nil {
		o.Prices = pricing.NewTable(nil)
	}
	return &Tracker{o: o, files: map[string]*fileEntry{}}
}

// Snapshot returns the last completed scan limited to the most recent days
// (0 = everything), and starts a background rescan when the data is stale. It
// never blocks on disk.
func (t *Tracker) Snapshot(days int) Report {
	t.mu.Lock()
	stale := t.done.IsZero() || t.o.Now().Sub(t.done) > t.o.MaxAge
	start := stale && !t.running
	if start {
		t.running = true
	}
	r := Report{
		GeneratedAt: t.done, Scanning: t.done.IsZero(), Files: t.nfiles, ScanMS: t.scanMS,
		TZ: t.o.Loc.String(),
	}
	rows := t.rows
	t.mu.Unlock()
	if t.o.Reports != nil {
		// Held in memory, so always current and independent of the transcript scan.
		if extra := t.o.Reports.rows(t.o.Loc); len(extra) > 0 {
			rows = append(append([]Row{}, rows...), extra...)
			sortRows(rows)
		}
	}

	if start {
		go func() { t.scan() }()
	}
	if days > 0 {
		cut := t.o.Now().In(t.o.Loc).AddDate(0, 0, -(days - 1)).Format("2006-01-02")
		i := sort.Search(len(rows), func(i int) bool { return rows[i].Date >= cut })
		rows = rows[i:]
		r.From = cut
	} else if len(rows) > 0 {
		r.From = rows[0].Date
	}
	if len(rows) > 0 {
		r.To = rows[len(rows)-1].Date
	}
	r.Rows = append([]Row{}, rows...)
	return r
}

// Scan performs a scan now, synchronously (for tests and one-shot use).
func (t *Tracker) Scan() {
	t.mu.Lock()
	t.running = true
	t.mu.Unlock()
	t.scan()
}

type source struct{ path, format string }

func (t *Tracker) sources() []source {
	var out []source
	claudeDirs := []string{}
	if d := t.o.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		claudeDirs = append(claudeDirs, d)
	}
	claudeDirs = append(claudeDirs, filepath.Join(t.o.Home, ".claude"), filepath.Join(t.o.Home, ".config", "claude"))
	claudeDirs = append(claudeDirs, t.o.ExtraDirs...)
	codexDir := t.o.Getenv("CODEX_HOME")
	if codexDir == "" {
		codexDir = filepath.Join(t.o.Home, ".codex")
	}
	seen := map[string]bool{}
	walk := func(root, format, prefix string) {
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") || !strings.HasPrefix(d.Name(), prefix) {
				return nil // unreadable or irrelevant; WalkDir does not follow symlinks
			}
			if !seen[p] {
				seen[p] = true
				out = append(out, source{p, format})
			}
			return nil
		})
	}
	for _, d := range claudeDirs {
		walk(filepath.Join(d, "projects"), "claude", "")
	}
	walk(filepath.Join(codexDir, "sessions"), "codex", "rollout-")
	return out
}

func (t *Tracker) scan() {
	began := time.Now()
	srcs := t.sources()

	// Reuse parsed files whose size and mtime are unchanged.
	t.mu.Lock()
	old := t.files
	t.mu.Unlock()
	next := make(map[string]*fileEntry, len(srcs))
	for _, s := range srcs {
		fi, err := os.Stat(s.path)
		if err != nil {
			continue
		}
		if e := old[s.path]; e != nil && e.size == fi.Size() && e.mod.Equal(fi.ModTime()) {
			next[s.path] = e
			continue
		}
		obs, recs, err := transcript.ParseUsageFile(s.path, s.format, t.o.Prices)
		if err != nil {
			t.o.Log.Debug("usage: skipping transcript", "path", s.path, "err", err)
			continue
		}
		next[s.path] = &fileEntry{size: fi.Size(), mod: fi.ModTime(), format: s.format, obs: obs, recs: recs}
	}

	rows := t.aggregate(next)

	t.mu.Lock()
	t.files, t.rows, t.nfiles = next, rows, len(next)
	t.scanMS = time.Since(began).Milliseconds()
	t.done = t.o.Now()
	t.running = false
	t.mu.Unlock()
}

type rowKey struct{ date, source, model string }

func (t *Tracker) aggregate(files map[string]*fileEntry) []Row {
	// Older files first, so a response repeated in a resumed session is attributed to the
	// file (and day) that logged it originally.
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Slice(paths, func(i, j int) bool {
		a, b := files[paths[i]], files[paths[j]]
		if !a.mod.Equal(b.mod) {
			return a.mod.Before(b.mod)
		}
		return paths[i] < paths[j]
	})
	var claude [][]transcript.Obs
	var recs []rec
	for _, p := range paths {
		e := files[p]
		if e.format == "claude" {
			claude = append(claude, e.obs)
		} else {
			for _, r := range e.recs {
				recs = append(recs, rec{"codex", r})
			}
		}
	}
	for _, r := range transcript.ReplayClaude(t.o.Prices, claude...) {
		recs = append(recs, rec{"claude", r})
	}

	acc := map[rowKey]*Row{}
	for _, x := range recs {
		r := x.r
		if r.Time.IsZero() {
			continue // cannot be placed on a day
		}
		model := pricing.Normalize(r.Model)
		if model == "" {
			model = "unknown"
		}
		k := rowKey{r.Time.In(t.o.Loc).Format("2006-01-02"), x.source, model}
		row := acc[k]
		if row == nil {
			row = &Row{Date: k.date, Source: k.source, Model: k.model}
			acc[k] = row
		}
		row.Requests += r.Requests
		row.Usage.Add(r.Usage)
		if r.Priced {
			row.CostUSD += r.CostUSD
		} else {
			row.UnpricedTokens += r.Usage.Total()
		}
	}
	rows := make([]Row, 0, len(acc))
	for _, r := range acc {
		rows = append(rows, *r)
	}
	sortRows(rows)
	return rows
}

// sortRows orders by date (which Snapshot relies on to cut the window), then
// source and model.
func sortRows(rows []Row) {
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.Date != b.Date {
			return a.Date < b.Date
		}
		if a.Source != b.Source {
			return a.Source < b.Source
		}
		return a.Model < b.Model
	})
}

type rec struct {
	source string
	r      transcript.Record
}
