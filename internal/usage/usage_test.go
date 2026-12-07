package usage

import (
	"maps"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ntkumar/agentctl/internal/pricing"
)

func put(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	for _, l := range lines {
		if _, err := f.WriteString(l + "\n"); err != nil {
			t.Fatal(err)
		}
	}
}

func asst(ts, id, model string, in, out int) string {
	return `{"type":"assistant","timestamp":"` + ts + `","requestId":"r-` + id + `","message":{"id":"m-` + id + `","role":"assistant","model":"` + model +
		`","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":` + itoa(in) + `,"output_tokens":` + itoa(out) + `}}}`
}

func itoa(n int) string {
	s := ""
	for ; n > 0; n /= 10 {
		s = string(rune('0'+n%10)) + s
	}
	if s == "" {
		return "0"
	}
	return s
}

func newTracker(t *testing.T, home string, loc *time.Location, now time.Time) *Tracker {
	t.Helper()
	return New(Options{
		Home: home, Loc: loc, Prices: pricing.NewTable(nil),
		Getenv: func(string) string { return "" }, Now: func() time.Time { return now },
	})
}

func byKey(rows []Row) map[string]Row {
	m := map[string]Row{}
	for _, r := range rows {
		m[r.Date+"|"+r.Source+"|"+r.Model] = r
	}
	return m
}

func TestBucketsByLocalDayAndModel(t *testing.T) {
	home := t.TempDir()
	// Tokyo is UTC+9: 20:30Z on Dec 5 is 05:30 on Dec 6 there, 23:30Z on Dec 4 is 08:30 on Dec 5.
	tokyo := time.FixedZone("JST", 9*3600)
	put(t, filepath.Join(home, ".claude", "projects", "p", "s1.jsonl"),
		asst("2026-12-04T23:30:00Z", "1", "claude-sonnet-4-5-20250929", 1000, 100),
		asst("2026-12-05T20:30:00Z", "2", "claude-sonnet-4-5-20250929", 2000, 200),
		asst("2026-12-05T20:31:00Z", "3", "claude-opus-4-5", 10, 10),
	)
	tr := newTracker(t, home, tokyo, time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
	tr.Scan()
	rep := tr.Snapshot(0)
	got := byKey(rep.Rows)

	a := got["2026-12-05|claude|claude-sonnet-4-5"]
	b := got["2026-12-06|claude|claude-sonnet-4-5"]
	if a.Usage.Input != 1000 || a.Requests != 1 {
		t.Fatalf("Dec 5 (Tokyo) row: %+v\nall: %+v", a, rep.Rows)
	}
	if b.Usage.Input != 2000 || b.Usage.Output != 200 {
		t.Fatalf("Dec 6 (Tokyo) row: %+v", b)
	}
	wantCost := (2000*3 + 200*15) / 1e6
	if math.Abs(b.CostUSD-wantCost) > 1e-12 {
		t.Fatalf("cost %v want %v (model name must be normalized, date suffix dropped)", b.CostUSD, wantCost)
	}
	if _, ok := got["2026-12-06|claude|claude-opus-4-5"]; !ok {
		t.Fatalf("missing opus row: %+v", rep.Rows)
	}
	if rep.TZ != "JST" || rep.Files != 1 || rep.Scanning {
		t.Fatalf("report meta: %+v", rep)
	}
}

func TestSubdirectoriesDedupeAndUnpriced(t *testing.T) {
	home := t.TempDir()
	line := asst("2026-12-05T10:00:00Z", "1", "claude-opus-4-5", 100, 10)
	put(t, filepath.Join(home, ".claude", "projects", "p", "main.jsonl"), line)
	// The same response also logged by a sub-agent file one level deeper.
	put(t, filepath.Join(home, ".claude", "projects", "p", "sess", "subagents", "agent-1.jsonl"), line,
		asst("2026-12-05T10:01:00Z", "2", "mystery-9", 50, 5))
	tr := newTracker(t, home, time.UTC, time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC))
	tr.Scan()
	got := byKey(tr.Snapshot(0).Rows)

	op := got["2026-12-05|claude|claude-opus-4-5"]
	if op.Requests != 1 || op.Usage.Input != 100 {
		t.Fatalf("duplicate response across files was double counted: %+v", op)
	}
	my := got["2026-12-05|claude|mystery-9"]
	if my.CostUSD != 0 || my.UnpricedTokens != 55 {
		t.Fatalf("unpriced usage must be flagged, not costed as $0: %+v", my)
	}
}

func TestCodexSource(t *testing.T) {
	home := t.TempDir()
	put(t, filepath.Join(home, ".codex", "sessions", "2026", "12", "05", "rollout-a.jsonl"),
		`{"timestamp":"2026-12-05T10:00:00Z","type":"turn_context","payload":{"model":"gpt-5-codex"}}`,
		`{"timestamp":"2026-12-05T10:00:01Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":900,"cached_input_tokens":400,"output_tokens":50,"reasoning_output_tokens":0}}}}`,
	)
	// Not a rollout file: ignored.
	put(t, filepath.Join(home, ".codex", "sessions", "2026", "12", "05", "notes.jsonl"), `{}`)
	tr := newTracker(t, home, time.UTC, time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC))
	tr.Scan()
	rep := tr.Snapshot(0)
	if len(rep.Rows) != 1 {
		t.Fatalf("rows: %+v", rep.Rows)
	}
	r := rep.Rows[0]
	if r.Source != "codex" || r.Usage.Input != 500 || r.Usage.CacheRead != 400 || r.UnpricedTokens != 950 || r.CostUSD != 0 {
		t.Fatalf("codex row: %+v", r)
	}
}

func TestWindowAndScanningFlag(t *testing.T) {
	home := t.TempDir()
	put(t, filepath.Join(home, ".claude", "projects", "p", "s.jsonl"),
		asst("2026-11-01T10:00:00Z", "1", "claude-opus-4-5", 1, 1),
		asst("2026-12-05T10:00:00Z", "2", "claude-opus-4-5", 2, 2),
		asst("2026-12-06T10:00:00Z", "3", "claude-opus-4-5", 3, 3),
	)
	tr := newTracker(t, home, time.UTC, time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))

	first := tr.Snapshot(7) // before any scan has completed
	if !first.Scanning || len(first.Rows) != 0 {
		t.Fatalf("first snapshot should say it is still scanning: %+v", first)
	}
	// The background scan started by Snapshot finishes on its own.
	var rep Report
	for i := 0; i < 200; i++ {
		if rep = tr.Snapshot(7); !rep.Scanning {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if rep.Scanning {
		t.Fatal("scan never completed")
	}
	if len(rep.Rows) != 2 || rep.From != "2026-11-30" || rep.To != "2026-12-06" {
		t.Fatalf("7-day window should keep Dec 5 and 6 only: from=%s to=%s rows=%+v", rep.From, rep.To, rep.Rows)
	}
	if all := tr.Snapshot(0); len(all.Rows) != 3 || all.From != "2026-11-01" {
		t.Fatalf("all-time: %+v", all)
	}
}

func TestUnchangedFilesAreNotReparsed(t *testing.T) {
	home := t.TempDir()
	p := filepath.Join(home, ".claude", "projects", "p", "s.jsonl")
	put(t, p, asst("2026-12-05T10:00:00Z", "1", "claude-opus-4-5", 1, 1))
	tr := newTracker(t, home, time.UTC, time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC))
	tr.Scan()
	e1 := tr.files[p]

	tr.Scan()
	if tr.files[p] != e1 {
		t.Fatal("an unchanged file was parsed again")
	}
	put(t, p, asst("2026-12-05T11:00:00Z", "2", "claude-opus-4-5", 2, 2))
	tr.Scan()
	if tr.files[p] == e1 {
		t.Fatal("a grown file was not parsed again")
	}
	if rows := tr.Snapshot(0).Rows; len(rows) != 1 || rows[0].Requests != 2 {
		t.Fatalf("rows after append: %+v", rows)
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	tr.Scan()
	if len(tr.Snapshot(0).Rows) != 0 {
		t.Fatal("a deleted transcript should drop out of the history")
	}
}

func TestEnvironmentOverridesAndMissingDirs(t *testing.T) {
	home, cfg := t.TempDir(), t.TempDir()
	put(t, filepath.Join(cfg, "projects", "p", "s.jsonl"), asst("2026-12-05T10:00:00Z", "1", "claude-opus-4-5", 4, 4))
	tr := New(Options{Home: home, Loc: time.UTC, Prices: pricing.NewTable(nil),
		Getenv: func(k string) string {
			if k == "CLAUDE_CONFIG_DIR" {
				return cfg
			}
			return ""
		}})
	tr.Scan()
	if rows := tr.Snapshot(0).Rows; len(rows) != 1 {
		t.Fatalf("CLAUDE_CONFIG_DIR not honored: %+v", rows)
	}
	empty := newTracker(t, t.TempDir(), time.UTC, time.Now())
	empty.Scan()
	if rep := empty.Snapshot(0); rep.Scanning || len(rep.Rows) != 0 || rep.Rows == nil {
		t.Fatalf("no transcripts at all should be a finished, empty (non-null) report: %+v", rep)
	}
}

func TestHourlyWindowUsesLocalHours(t *testing.T) {
	home := t.TempDir()
	ist := time.FixedZone("IST", 5*3600+30*60) // local hours start at :30 UTC
	put(t, filepath.Join(home, ".claude", "projects", "p", "s1.jsonl"),
		asst("2026-12-05T12:29:00Z", "1", "claude-opus-4-5", 1, 0),   // 17:59 on the 5th: before the window
		asst("2026-12-05T12:30:00Z", "2", "claude-opus-4-5", 10, 0),  // 18:00, its first hour
		asst("2026-12-06T11:29:00Z", "3", "claude-opus-4-5", 100, 0), // 16:59
		asst("2026-12-06T11:31:00Z", "4", "claude-opus-4-5", 1000, 0),
		asst("2026-12-06T12:00:00Z", "5", "claude-opus-4-5", 10000, 0), // 17:30, same hour
	)
	// 17:45 on the 6th, local time.
	tr := newTracker(t, home, ist, time.Date(2026, 12, 6, 12, 15, 0, 0, time.UTC))
	tr.Scan()
	rep := tr.HourlySnapshot(24)
	if len(rep.Hours) != 24 || rep.Hours[0] != "2026-12-05T18:00:00+05:30" || rep.Hours[23] != "2026-12-06T17:00:00+05:30" {
		t.Fatalf("hours: %v", rep.Hours)
	}
	got := map[string]int64{}
	for _, r := range rep.Rows {
		got[r.Hour] += r.Usage.Input
	}
	want := map[string]int64{"2026-12-05T18:00:00+05:30": 10, "2026-12-06T16:00:00+05:30": 100, "2026-12-06T17:00:00+05:30": 11000}
	if !maps.Equal(got, want) {
		t.Fatalf("by hour: %v want %v", got, want)
	}
	for _, r := range tr.Snapshot(0).Rows {
		if r.Hour != "" {
			t.Fatalf("daily report has an hour: %+v", r)
		}
	}
}
