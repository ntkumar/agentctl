package transcript

import (
	"math"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ntkumar/agentctl/internal/pricing"
)

func sum(recs []Record) (u pricing.Usage, cost float64, reqs int) {
	for _, r := range recs {
		u.Add(r.Usage)
		cost += r.CostUSD
		reqs += r.Requests
	}
	return
}

// The history scan and the live tailer must agree on every file: the dedupe and
// cost rule is shared, so any drift shows up here.
func TestHistoryMatchesLiveTailer(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, sid+".jsonl")
	lines := append([]string{}, claudeLines...)
	lines = append(lines,
		// a second response, and a synthetic line that must not count
		`{"type":"assistant","timestamp":"2026-12-05T10:05:00Z","requestId":"req_2","message":{"id":"msg_2","role":"assistant","model":"claude-opus-4-5","content":[{"type":"text","text":"done"}],"usage":{"input_tokens":10,"output_tokens":20}}}`,
		`{"type":"assistant","timestamp":"2026-12-05T10:05:01Z","requestId":"req_3","message":{"id":"msg_3","role":"assistant","model":"<synthetic>","content":[{"type":"text","text":"x"}],"usage":{"input_tokens":999,"output_tokens":999}}}`,
		// an unpriced model
		`{"type":"assistant","timestamp":"2026-12-05T10:06:00Z","requestId":"req_4","message":{"id":"msg_4","role":"assistant","model":"mystery-1","content":[{"type":"text","text":"y"}],"usage":{"input_tokens":7,"output_tokens":3}}}`,
	)
	write(t, p, lines...)
	tb := pricing.NewTable(nil)

	tl := NewClaude(p, "", MatchHeuristic, tb)
	if _, err := tl.Poll(1 << 20); err != nil {
		t.Fatal(err)
	}
	live := tl.Session()

	obs, recs, err := ParseUsageFile(p, "claude", tb)
	if err != nil || len(recs) != 0 {
		t.Fatalf("err=%v recs=%d (claude yields observations, not records)", err, len(recs))
	}
	u, cost, reqs := sum(ReplayClaude(tb, obs))
	if u != live.Usage || reqs != live.Requests || math.Abs(cost-live.CostUSD) > 1e-12 {
		t.Fatalf("history %+v cost=%v reqs=%d\nlive    %+v cost=%v reqs=%d", u, cost, reqs, live.Usage, live.CostUSD, live.Requests)
	}
	if !live.Unpriced {
		t.Fatal("fixture should include unpriced usage")
	}
}

func TestReplayDedupesAcrossFiles(t *testing.T) {
	tb := pricing.NewTable(nil)
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.jsonl"), filepath.Join(dir, "b.jsonl")
	write(t, a, claudeLines...)
	// A resumed session or sub-agent file repeating the same responses.
	write(t, b, claudeLines...)
	oa, _, _ := ParseUsageFile(a, "claude", tb)
	ob, _, _ := ParseUsageFile(b, "claude", tb)

	one, c1, r1 := sum(ReplayClaude(tb, oa))
	both, c2, r2 := sum(ReplayClaude(tb, oa, ob))
	if one != both || r1 != r2 || math.Abs(c1-c2) > 1e-12 {
		t.Fatalf("duplicate file changed the total: %+v vs %+v", one, both)
	}
	if r1 != 1 {
		t.Fatalf("requests %d", r1)
	}
}

func TestCodexHistoryDeltasAndReset(t *testing.T) {
	p := filepath.Join(t.TempDir(), "rollout-x.jsonl")
	tc := func(ts string, in, cached, out int) string {
		return `{"timestamp":"` + ts + `","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":` +
			itoa(in) + `,"cached_input_tokens":` + itoa(cached) + `,"output_tokens":` + itoa(out) + `,"reasoning_output_tokens":0}}}}`
	}
	write(t, p,
		`{"timestamp":"2026-12-05T10:00:00Z","type":"turn_context","payload":{"model":"gpt-5-codex"}}`,
		tc("2026-12-05T10:00:01Z", 1000, 400, 100),
		tc("2026-12-05T10:00:02Z", 1000, 400, 100), // repeated total: adds nothing
		tc("2026-12-05T10:00:03Z", 1500, 600, 180),
		tc("2026-12-05T10:00:04Z", 50, 0, 10), // counter went down: it restarted
	)
	_, recs, err := ParseUsageFile(p, "codex", pricing.NewTable(nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 3 {
		t.Fatalf("records %d: %+v", len(recs), recs)
	}
	u, _, reqs := sum(recs)
	// 1000-400 in + 400 cached + 100 out, then +300 in(net) +200 cached +80 out, then the restart's 50 + 10.
	want := pricing.Usage{Input: 600 + 300 + 50, CacheRead: 600, Output: 190}
	if u != want || reqs != 3 {
		t.Fatalf("usage %+v want %+v reqs %d", u, want, reqs)
	}
	for _, r := range recs {
		if r.Model != "gpt-5-codex" || r.Priced {
			t.Fatalf("model/priced: %+v", r)
		}
	}
}

func TestParseUsageFileSkipsOversizeLine(t *testing.T) {
	p := filepath.Join(t.TempDir(), "big.jsonl")
	huge := `{"type":"user","timestamp":"2026-12-05T10:00:00Z","message":{"role":"user","content":"` + strings.Repeat("x", maxHistoryLine+1024) + `","usage":{}}}`
	write(t, p, huge, claudeLines[1])
	obs, _, err := ParseUsageFile(p, "claude", pricing.NewTable(nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(obs) != 1 || obs[0].Key != "msg_1|req_1" {
		t.Fatalf("the line after an oversize one must still be read: %+v", obs)
	}
}

func TestParseUsageFileLongButAcceptableLine(t *testing.T) {
	// Longer than the reader's buffer but well under the cap: must be parsed.
	p := filepath.Join(t.TempDir(), "long.jsonl")
	pad := strings.Repeat("y", 600<<10)
	write(t, p, `{"type":"assistant","timestamp":"2026-12-05T10:00:02Z","requestId":"r","message":{"id":"m","role":"assistant","model":"claude-opus-4-5","content":[{"type":"text","text":"`+pad+`"}],"usage":{"input_tokens":5,"output_tokens":6}}}`)
	obs, _, err := ParseUsageFile(p, "claude", pricing.NewTable(nil))
	if err != nil || len(obs) != 1 || obs[0].Usage.Input != 5 {
		t.Fatalf("err=%v obs=%+v", err, obs)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}
