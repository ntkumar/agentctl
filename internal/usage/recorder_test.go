package usage

import (
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ntkumar/agentctl/internal/pricing"
)

var day1 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func open(t *testing.T, path string) *Recorder {
	t.Helper()
	r, err := OpenRecorder(path, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// send records a running total of n input tokens on claude-haiku-4-5 ($1/MTok).
func send(r *Recorder, run string, n int64, at time.Time) {
	r.Record(Sample{ID: "a", Run: run, Model: "claude-haiku-4-5", Usage: &pricing.Usage{Input: n}, At: at})
}

func totals(r *Recorder) (tokens int64, cost float64, unpriced int64) {
	for _, row := range r.rows(time.UTC, false) {
		tokens += row.Usage.Total()
		cost += row.CostUSD
		unpriced += row.UnpricedTokens
	}
	return
}

func want(t *testing.T, r *Recorder, tokens int64, cost float64) {
	t.Helper()
	n, c, _ := totals(r)
	if n != tokens || math.Abs(c-cost) > 1e-9 {
		t.Fatalf("tokens=%d cost=%v, want %d %v", n, c, tokens, cost)
	}
}

func lines(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "\n")
}

func TestRunningTotalsAndDaemonRestart(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "u.jsonl")
	r := open(t, p)
	send(r, "1:1", 1_000_000, day1)
	send(r, "1:1", 1_000_000, day1.Add(time.Second)) // heartbeat, nothing new
	send(r, "1:1", 3_000_000, day1.Add(2*time.Second))
	want(t, r, 3_000_000, 3)
	if n := lines(t, p); n != 2 {
		t.Fatalf("unchanged heartbeat was written: %d lines", n)
	}
	if fi, _ := os.Stat(p); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}

	r = open(t, p) // restart: the same total must not count again
	want(t, r, 3_000_000, 3)
	send(r, "1:1", 3_000_000, day1.Add(time.Minute))
	send(r, "1:1", 4_000_000, day1.Add(24*time.Hour))
	want(t, r, 4_000_000, 4)
	rows := r.rows(time.UTC, false)
	if len(rows) != 2 {
		t.Fatalf("want two days, got %+v", rows)
	}
	for _, row := range rows {
		if row.Source != "report" || row.Model != "claude-haiku-4-5" {
			t.Fatalf("row %+v", row)
		}
	}
}

func TestAgentRestarts(t *testing.T) {
	r := open(t, filepath.Join(t.TempDir(), "u.jsonl"))
	send(r, "1:1", 100, day1)
	send(r, "2:2", 500, day1) // new process already past the old total: all new
	want(t, r, 600, 600e-6)

	// Without a run identity only a falling total shows a restart.
	r = open(t, filepath.Join(t.TempDir(), "v.jsonl"))
	send(r, "", 500, day1)
	send(r, "", 700, day1)
	send(r, "", 50, day1)
	send(r, "", 80, day1)
	want(t, r, 780, 780e-6)
}

func TestRunIdentityAppearingOrLost(t *testing.T) {
	r := open(t, filepath.Join(t.TempDir(), "u.jsonl"))
	send(r, "", 100, day1)
	send(r, "7:7", 150, day1) // pid resolved later: same agent, not a new run
	send(r, "", 170, day1)    // and lost again
	send(r, "7:7", 200, day1)
	want(t, r, 200, 200e-6)
}

func TestReportedCost(t *testing.T) {
	p := filepath.Join(t.TempDir(), "u.jsonl")
	r := open(t, p)
	cost := func(usd float64) {
		r.Record(Sample{ID: "a", Run: "1:1", Model: "mystery", Cost: &usd, At: day1})
	}
	cost(1)
	cost(1.5)
	r = open(t, p)
	cost(1.5)
	want(t, r, 0, 1.5)
	cost(0.25) // fell: a restart, so all of it is new
	want(t, r, 0, 1.75)
}

func TestCostStartingPartwayIsNotDoubled(t *testing.T) {
	r := open(t, filepath.Join(t.TempDir(), "u.jsonl"))
	send(r, "1:1", 1_000_000, day1) // priced here at $1
	c := 2.5
	r.Record(Sample{ID: "a", Run: "1:1", Model: "claude-haiku-4-5", Usage: &pricing.Usage{Input: 2_000_000}, Cost: &c, At: day1})
	want(t, r, 2_000_000, 2.5)
	// A later report that omits cost_usd must not be priced on top.
	send(r, "1:1", 3_000_000, day1)
	want(t, r, 3_000_000, 2.5)
}

func TestUnknownModelIsUnpriced(t *testing.T) {
	r := open(t, filepath.Join(t.TempDir(), "u.jsonl"))
	r.Record(Sample{ID: "a", Model: "mystery", Usage: &pricing.Usage{Input: 10}, At: day1})
	r.Record(Sample{ID: "b", Usage: &pricing.Usage{Output: 5}, At: day1})
	n, c, un := totals(r)
	if n != 15 || c != 0 || un != 15 {
		t.Fatalf("tokens=%d cost=%v unpriced=%d", n, c, un)
	}
}

func TestStatusOnlyReportsWriteNothing(t *testing.T) {
	p := filepath.Join(t.TempDir(), "u.jsonl")
	r := open(t, p)
	r.Record(Sample{ID: "a", At: day1})
	send(r, "1:1", 0, day1)
	if n := lines(t, p); n != 0 {
		t.Fatalf("%d lines", n)
	}
}

func TestPartialLineAndCompaction(t *testing.T) {
	p := filepath.Join(t.TempDir(), "u.jsonl")
	r := open(t, p)
	for i := 1; i <= 500; i++ {
		send(r, "1:1", int64(i), day1.Add(time.Duration(i)*time.Second))
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"t":"2026-12-01T1`); err != nil { // crash mid-write
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	r = open(t, p)
	want(t, r, 500, 500e-6)
	if n := lines(t, p); n != 2 { // one 15-minute bucket and one run state
		t.Fatalf("not compacted: %d lines", n)
	}
	send(r, "1:1", 600, day1.Add(time.Hour))
	r = open(t, p)
	want(t, r, 600, 600e-6)
}

func TestOldRunsExpireButLatestStays(t *testing.T) {
	p := filepath.Join(t.TempDir(), "u.jsonl")
	r := open(t, p)
	old := time.Now().Add(-2 * runExpiry)
	send(r, "1:1", 100, old)
	send(r, "2:2", 100, old)
	r = open(t, p)
	if len(r.runs) != 1 || r.lastRun["a"] != "2:2" {
		t.Fatalf("runs=%v last=%v", r.runs, r.lastRun)
	}
	send(r, "2:2", 100, time.Now())
	want(t, r, 200, 200e-6)
}

func TestSnapshotIncludesReportsInDateOrder(t *testing.T) {
	r := open(t, filepath.Join(t.TempDir(), "u.jsonl"))
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	send(r, "1:1", 10, now.AddDate(0, 0, -40))
	send(r, "1:1", 30, now)
	tr := New(Options{Home: t.TempDir(), Loc: time.UTC, Reports: r,
		Now: func() time.Time { return now }, Getenv: func(string) string { return "" }})
	tr.Scan()
	if all := tr.Snapshot(0); len(all.Rows) != 2 || all.From != "2026-10-28" || all.To != "2026-12-07" {
		t.Fatalf("%+v", all)
	}
	if week := tr.Snapshot(7); len(week.Rows) != 1 || week.Rows[0].Usage.Input != 20 {
		t.Fatalf("%+v", week)
	}
}

func TestReportsInTheHourlyWindow(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+30*60)
	r, err := OpenRecorder(filepath.Join(t.TempDir(), "usage.jsonl"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 6, 12, 31, 0, 0, time.UTC) // 18:01 local
	r.Record(Sample{ID: "a", Model: "claude-opus-4-5", Usage: &pricing.Usage{Input: 7}, At: at})
	tr := New(Options{Home: t.TempDir(), Loc: ist, Reports: r, Getenv: func(string) string { return "" },
		Now: func() time.Time { return at.Add(time.Hour) }})
	tr.Scan()
	rows := tr.HourlySnapshot(24).Rows
	if len(rows) != 1 || rows[0].Hour != "2026-12-06T18:00:00+05:30" || rows[0].Usage.Input != 7 {
		t.Fatalf("hourly rows: %+v", rows)
	}
	if daily := tr.Snapshot(0).Rows; len(daily) != 1 || daily[0].Hour != "" {
		t.Fatalf("daily rows: %+v", daily)
	}
}
