package transcript

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ntkumar/agentctl/internal/pricing"
)

func write(t *testing.T, path string, lines ...string) {
	t.Helper()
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

const sid = "0f8e2b5c-1111-4222-8333-944455556666"

// Two content blocks of one response share message.id/requestId; the second
// carries the final (larger) output count.
var claudeLines = []string{
	`{"type":"user","sessionId":"` + sid + `","timestamp":"2026-12-05T10:00:00Z","message":{"role":"user","content":"fix the failing test"}}`,
	`{"type":"assistant","timestamp":"2026-12-05T10:00:02Z","requestId":"req_1","message":{"id":"msg_1","role":"assistant","model":"claude-sonnet-4-5-20250929","content":[{"type":"text","text":"Running tests."}],"usage":{"input_tokens":100,"output_tokens":5,"cache_creation_input_tokens":1000,"cache_read_input_tokens":2000,"cache_creation":{"ephemeral_5m_input_tokens":1000,"ephemeral_1h_input_tokens":0}}}}`,
	`{"type":"assistant","timestamp":"2026-12-05T10:00:03Z","requestId":"req_1","message":{"id":"msg_1","role":"assistant","model":"claude-sonnet-4-5-20250929","content":[{"type":"tool_use","id":"tu_1","name":"Bash","input":{"command":"go test ./...","description":"run tests"}}],"usage":{"input_tokens":100,"output_tokens":50,"cache_creation_input_tokens":1000,"cache_read_input_tokens":2000}}}`,
}

func TestClaudeDedupeAndState(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, sid+".jsonl")
	write(t, p, claudeLines...)
	tl := NewClaude(p, "", MatchHeuristic, pricing.NewTable(nil))
	evs, err := tl.Poll(1 << 20)
	if err != nil {
		t.Fatal(err)
	}
	s := tl.Session()
	if s.ID != sid || s.Requests != 1 {
		t.Fatalf("session id/requests: %+v", s)
	}
	want := pricing.Usage{Input: 100, Output: 50, CacheWrite5m: 1000, CacheRead: 2000}
	if s.Usage != want {
		t.Fatalf("usage %+v want %+v", s.Usage, want)
	}
	wantCost := (100*3 + 50*15 + 1000*3.75 + 2000*0.30) / 1e6
	if math.Abs(s.CostUSD-wantCost) > 1e-12 {
		t.Fatalf("cost %v want %v", s.CostUSD, wantCost)
	}
	if s.LastRole != RoleAssistantTool {
		t.Fatalf("last role %q", s.LastRole)
	}
	if len(evs) != 3 || evs[0].Type != "prompt" || evs[2].Summary != "Bash: go test ./..." {
		t.Fatalf("events %+v", evs)
	}

	// Tool result, then a final text answer from a NEW response -> waiting on user.
	write(t, p,
		`{"type":"user","timestamp":"2026-12-05T10:00:09Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","is_error":true,"content":"FAIL: TestX"}]}}`,
		`{"type":"assistant","timestamp":"2026-12-05T10:00:10Z","requestId":"req_2","message":{"id":"msg_2","role":"assistant","model":"claude-sonnet-4-5-20250929","content":[{"type":"text","text":"Fixed."}],"usage":{"input_tokens":10,"output_tokens":3}}}`,
	)
	evs, _ = tl.Poll(1 << 20)
	s = tl.Session()
	if s.LastRole != RoleAssistantText || s.Requests != 2 || s.Usage.Output != 53 {
		t.Fatalf("after turn: %+v", s)
	}
	if len(evs) != 2 || evs[0].Type != "error" || !strings.Contains(evs[0].Summary, "FAIL") {
		t.Fatalf("events %+v", evs)
	}

	// Esc interrupt keeps the agent waiting for input.
	write(t, p, `{"type":"user","timestamp":"2026-12-05T10:01:00Z","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user for tool use]"}]}}`)
	_, _ = tl.Poll(1 << 20)
	if tl.Session().LastRole != RoleAssistantText {
		t.Fatalf("interrupt: %q", tl.Session().LastRole)
	}
}

func TestTailerPartialLinesAndTruncation(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, sid+".jsonl")
	full := claudeLines[0] + "\n"
	half := len(full) / 2
	if err := os.WriteFile(p, []byte(full[:half]), 0o644); err != nil {
		t.Fatal(err)
	}
	tl := NewClaude(p, "", MatchFD, pricing.NewTable(nil))
	if evs, _ := tl.Poll(1 << 20); len(evs) != 0 {
		t.Fatalf("partial line produced events: %+v", evs)
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(full[half:]); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if evs, _ := tl.Poll(1 << 20); len(evs) != 1 || evs[0].Summary != "fix the failing test" {
		t.Fatalf("completed line: %+v", evs)
	}
	// Truncate: tailer must reset and re-read from the start.
	if err := os.WriteFile(p, []byte(claudeLines[1]+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := tl.Poll(1 << 20); err != nil {
		t.Fatal(err)
	}
	if s := tl.Session(); s.Requests != 1 || s.Usage.Output != 5 || s.Match != MatchFD {
		t.Fatalf("after truncate: %+v", s)
	}
}

func TestBackfillIsBounded(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, sid+".jsonl")
	for i := 0; i < 40; i++ {
		write(t, p, `{"type":"user","timestamp":"2026-12-05T10:00:00Z","message":{"role":"user","content":"hello"}}`)
	}
	tl := NewClaude(p, "", MatchFD, pricing.NewTable(nil))
	if evs, _ := tl.Poll(1 << 20); len(evs) != backfillKeep {
		t.Fatalf("backfill returned %d events", len(evs))
	}
	write(t, p, `{"type":"user","timestamp":"2026-12-05T10:00:00Z","message":{"role":"user","content":"x"}}`, `{"type":"user","timestamp":"2026-12-05T10:00:00Z","message":{"role":"user","content":"y"}}`)
	if evs, _ := tl.Poll(1 << 20); len(evs) != 2 {
		t.Fatalf("live poll returned %d events", len(evs))
	}
}

func TestCodex(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "rollout-2026-12-05T10-00-00-"+sid+".jsonl")
	write(t, p,
		`{"timestamp":"2026-12-05T10:00:00Z","type":"session_meta","payload":{"id":"`+sid+`","cwd":"/work/repo"}}`,
		`{"timestamp":"2026-12-05T10:00:01Z","type":"turn_context","payload":{"cwd":"/work/repo","model":"gpt-5-codex"}}`,
		`{"timestamp":"2026-12-05T10:00:01Z","type":"event_msg","payload":{"type":"user_message","message":"add retries"}}`,
		`{"timestamp":"2026-12-05T10:00:02Z","type":"response_item","payload":{"type":"function_call","name":"shell","arguments":"{\"command\":[\"bash\",\"-lc\",\"rg retry\"]}","call_id":"c1"}}`,
		`{"timestamp":"2026-12-05T10:00:03Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":5000,"cached_input_tokens":4000,"output_tokens":300,"reasoning_output_tokens":120,"total_tokens":5300}}}}`,
		`{"timestamp":"2026-12-05T10:00:04Z","type":"event_msg","payload":{"type":"token_count","info":null}}`,
	)
	tb := pricing.NewTable(nil)
	tl := NewCodex(p, MatchHeuristic, tb)
	evs, err := tl.Poll(1 << 20)
	if err != nil {
		t.Fatal(err)
	}
	s := tl.Session()
	if s.ID != sid || s.Model != "gpt-5-codex" || s.LastRole != RoleAssistantTool {
		t.Fatalf("session %+v", s)
	}
	if s.Usage != (pricing.Usage{Input: 1000, CacheRead: 4000, Output: 300, Reasoning: 120}) || !s.Unpriced {
		t.Fatalf("usage %+v unpriced=%v", s.Usage, s.Unpriced)
	}
	if len(evs) != 2 || evs[1].Summary != "shell: bash -lc rg retry" {
		t.Fatalf("events %+v", evs)
	}

	idx := NewCodexIndex()
	if got := idx.sessionCwd(p); got != "/work/repo" {
		t.Fatalf("index cwd %q", got)
	}
}

func TestDiscovery(t *testing.T) {
	fds := []string{"/dev/null", "/tmp/claude-1000/-home-k-src-agentctl/" + sid + "/tasks"}
	if got := ClaudeSessionFromFDs(fds); got != sid {
		t.Fatalf("fd session %q", got)
	}
	if got := ClaudeSessionFromArgs([]string{"claude", "--resume", sid}); got != sid {
		t.Fatalf("argv %q", got)
	}
	if got := ClaudeSessionFromArgs([]string{"claude", "--resume=" + sid}); got != sid {
		t.Fatalf("argv= %q", got)
	}
	if got := ClaudeSessionFromArgs([]string{"claude", "-r"}); got != "" {
		t.Fatalf("bare -r %q", got)
	}
	dirs := ClaudeProjectDirs("/h/.claude", "/home/k/my.repo_x")
	want0, want1 := filepath.Join("/h/.claude", "projects", "-home-k-my-repo-x"), filepath.Join("/h/.claude", "projects", "-home-k-my-repo_x")
	if len(dirs) != 2 || dirs[0] != want0 || dirs[1] != want1 { // OS-specific separators
		t.Fatalf("dirs %v", dirs)
	}
	if CodexFromFDs([]string{"/h/.codex/sessions/2026/12/05/rollout-x.jsonl"}) == "" {
		t.Fatal("codex fd")
	}
}

func TestClaudeSessionFromForkedArgs(t *testing.T) {
	const other = "99999999-1111-4222-8333-944455556666"
	for _, tc := range []struct {
		argv []string
		want string
	}{
		{[]string{"claude", "--resume", other, "--fork-session", "--session-id", sid}, sid},
		{[]string{"claude", "--resume", other, "--fork-session"}, ""},
		{[]string{"claude", "--resume", other}, other},
	} {
		if got := ClaudeSessionFromArgs(tc.argv); got != tc.want {
			t.Errorf("%v: got %q want %q", tc.argv, got, tc.want)
		}
	}
}
