package monitor

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ntkumar/agentctl/internal/classify"
	"github.com/ntkumar/agentctl/internal/pricing"
	"github.com/ntkumar/agentctl/internal/sysproc"
)

func copyBin(t *testing.T, src, dst string) {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, b, 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "darwin" {
		// A copied system binary keeps a signature that is only valid at its original
		// path, and Apple Silicon kills it on exec. Re-sign it ad hoc.
		if out, err := exec.Command("codesign", "--force", "--sign", "-", dst).CombinedOutput(); err != nil {
			t.Logf("codesign %s: %v: %s", dst, err, out)
		}
	}
}

func newTestMonitor(t *testing.T, home string, rules ...classify.Rule) (*Monitor, *Hub) {
	t.Helper()
	hub := NewHub(500)
	m, err := New(Options{
		ProcRoot: "/proc", Home: home, Interval: time.Second,
		Classifier: classify.New(rules), Prices: pricing.NewTable(nil),
		ExitedRetention: time.Minute, ReportTimeout: time.Minute, Hub: hub,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return m, hub
}

func find(st *State, pred func(Agent) bool) *Agent {
	for i := range st.Agents {
		if pred(st.Agents[i]) {
			return &st.Agents[i]
		}
	}
	return nil
}

// procState reads one process's scheduler state through the platform layer,
// so the same test runs against /proc on Linux and ps on macOS.
func procState(t *testing.T, pid int) (state byte, ok bool) {
	t.Helper()
	src, err := sysproc.New("/proc")
	if err != nil {
		t.Skip(err)
	}
	procs, err := src.Scan()
	if err != nil {
		t.Fatal(err)
	}
	if p := procs[pid]; p != nil {
		return p.State, true
	}
	return 0, false
}

func waitState(t *testing.T, pid int, want byte) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if st, ok := procState(t, pid); ok && st == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("pid %d never reached state %c", pid, want)
}

// End to end against the real /proc: a fake agent (a renamed /bin/sh) that
// spawns a fake MCP server (a renamed /bin/sleep), plus a transcript. The fake
// uses its own rule and name so that, when the test itself runs under a real
// Claude Code, Tick's same-name-ancestor dedupe does not drop it.
func TestAgentDiscoveryTranscriptAndControl(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs process discovery, which Windows does not have yet")
	}
	bin, home, work := t.TempDir(), t.TempDir(), t.TempDir()
	// Both fakes are copies of sh. Copying sleep is not an option: on current Ubuntu it is a
	// multi-call coreutils binary that refuses to run under another name.
	copyBin(t, "/bin/sh", filepath.Join(bin, "e2e-agent"))
	copyBin(t, "/bin/sh", filepath.Join(bin, "mcp-server-fetch"))

	cmd := exec.Command(filepath.Join(bin, "e2e-agent"), "-c", filepath.Join(bin, "mcp-server-fetch")+" -c 'sleep 300 & wait' & wait")
	cmd.Dir = work
	cmd.Env = append(os.Environ(), "TMUX=/tmp/tmux-test/default,1,0", "TMUX_PANE=%7")
	var agentErr bytes.Buffer
	cmd.Stderr = &agentErr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })

	cwd, _ := filepath.EvalSymlinks(work)
	projDir := filepath.Join(home, ".claude", "projects", regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(cwd, "-"))
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sid := "0f8e2b5c-1111-4222-8333-944455556666"
	line := `{"type":"assistant","sessionId":"` + sid + `","timestamp":"` + time.Now().UTC().Format(time.RFC3339) +
		`","requestId":"r1","message":{"id":"m1","role":"assistant","model":"claude-opus-4-5","content":[{"type":"text","text":"done"}],"usage":{"input_tokens":1000,"output_tokens":100}}}` + "\n"
	if err := os.WriteFile(filepath.Join(projDir, sid+".jsonl"), []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}

	m, hub := newTestMonitor(t, home, classify.Rule{Name: "E2E Agent", Programs: []string{"e2e-agent"}, Transcript: "claude"})
	time.Sleep(100 * time.Millisecond) // let the child spawn
	m.Tick(time.Now())
	// CPU is a delta between ticks. macOS reports CPU time in 10 ms steps, so over a short
	// interval a single step looks like a busy process; tick until the fakes have settled.
	var st *State
	var agent *Agent
	for i := 0; i < 20; i++ {
		time.Sleep(250 * time.Millisecond)
		m.Tick(time.Now())
		st = hub.Latest()
		agent = find(st, func(a Agent) bool { return a.PID == cmd.Process.Pid })
		if agent != nil && agent.Status == StatusWaiting {
			break
		}
	}
	if agent == nil {
		// Say what the platform layer saw, so a failure on a platform we cannot reproduce
		// locally (macOS CI) is diagnosable from the log.
		seen := "not listed by Scan"
		if src, err := sysproc.New("/proc"); err == nil {
			if procs, err := src.Scan(); err == nil {
				if p := procs[cmd.Process.Pid]; p != nil {
					seen = fmt.Sprintf("Scan sees comm=%q state=%c cmdline=%q", p.Comm, p.State, p.Cmdline)
				}
			}
		}
		alive := cmd.Process.Signal(syscall.Signal(0)) == nil
		t.Fatalf("agent pid %d not found in %+v (process alive=%v; %s; stderr=%q)", cmd.Process.Pid, st.Agents, alive, seen, agentErr.String())
	}
	// macOS cannot read a process environment, so there is no tmux pane there.
	if agent.Kind != KindAgent || agent.Name != "E2E Agent" || (runtime.GOOS == "linux" && agent.TmuxPane != "%7") || agent.Procs < 2 {
		t.Fatalf("agent fields: %+v", agent)
	}
	if agent.Session == nil || agent.Session.ID != sid || agent.Usage.Output != 100 {
		t.Fatalf("session not attached: %+v", agent.Session)
	}
	wantCost := (1000*5 + 100*25) / 1e6
	if fmt.Sprintf("%.6f", agent.CostUSD) != fmt.Sprintf("%.6f", wantCost) {
		t.Fatalf("cost %v want %v", agent.CostUSD, wantCost)
	}
	if agent.Status != StatusWaiting {
		t.Fatalf("status %s (%s)", agent.Status, agent.StatusNote)
	}
	mcp := find(st, func(a Agent) bool { return a.Kind == KindMCP && a.ParentID == agent.ID })
	if mcp == nil || mcp.Name != "mcp-server-fetch" {
		t.Fatalf("mcp child not attributed: %+v", st.Agents)
	}

	// Pause the tree, verify both processes stopped, resume.
	if err := m.Control(agent.ID, ActPause, true); err != nil {
		t.Fatal(err)
	}
	waitState(t, agent.PID, 'T')
	waitState(t, mcp.PID, 'T')
	m.Tick(time.Now())
	if a := find(hub.Latest(), func(a Agent) bool { return a.ID == agent.ID }); a.Status != StatusPaused || a.Controls[0] != ActResume {
		t.Fatalf("after pause: %s %v", a.Status, a.Controls)
	}
	if err := m.Control(agent.ID, ActPause, true); err != ErrNotAllowed {
		t.Fatalf("double pause should be rejected, got %v", err)
	}
	if err := m.Control(agent.ID, ActResume, true); err != nil {
		t.Fatal(err)
	}
	waitState(t, mcp.PID, 'S')

	// Kill the tree; the agent must be reported as exited.
	if err := m.Control(agent.ID, ActKill, true); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	m.Tick(time.Now())
	if a := find(hub.Latest(), func(a Agent) bool { return a.ID == agent.ID }); a == nil || a.Status != StatusExited || len(a.Controls) != 0 {
		t.Fatalf("after kill: %+v", a)
	}
	if err := m.Control(agent.ID, ActKill, true); err != ErrNotAllowed {
		t.Fatalf("control on exited agent: %v", err)
	}
	var sawKill bool
	for _, e := range hub.Since(0, 0) {
		sawKill = sawKill || (e.Type == "control" && strings.HasPrefix(e.Summary, "kill"))
	}
	if !sawKill {
		t.Fatal("no control event recorded")
	}
}

func TestStalePIDIsNotSignalled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs process discovery, which Windows does not have yet")
	}
	m, _ := newTestMonitor(t, t.TempDir())
	cmd := exec.Command("/bin/sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	// Forge a tracked entry whose start time does not match the live process.
	m.tracked["p:x"] = &tracked{a: Agent{ID: "p:x", PID: cmd.Process.Pid, Controls: []string{ActKill}}, startTicks: 1}
	if err := m.Control("p:x", ActKill, false); err == nil {
		t.Fatal("expected stale-identity error")
	}
	if st, ok := procState(t, cmd.Process.Pid); !ok || st == 'Z' {
		t.Fatal("process was signalled despite identity mismatch")
	}
}

func TestIngest(t *testing.T) {
	m, hub := newTestMonitor(t, t.TempDir())
	cost := 0.5
	err := m.Ingest(Report{ID: "support-1", Name: "Support triage", Status: "waiting", Model: "claude-haiku-4-5",
		PID: os.Getpid(), Usage: &ReportUsage{Input: 1_000_000}, Meta: map[string]string{"tenant": "acme"},
		Events: []ReportEvent{{Type: "tool", Summary: "ticket_lookup"}}})
	if err != nil {
		t.Fatal(err)
	}
	m.Tick(time.Now())
	a := find(hub.Latest(), func(a Agent) bool { return a.ID == "r:support-1" })
	if a == nil || a.Kind != KindPlatform || a.Status != StatusWaiting || a.CostUSD != 1 || a.Meta["tenant"] != "acme" || (runtime.GOOS != "windows" && a.PID != os.Getpid()) {
		t.Fatalf("report agent: %+v", a)
	}
	if err := m.Ingest(Report{ID: "support-1", CostUSD: &cost, Done: true}); err != nil {
		t.Fatal(err)
	}
	m.Tick(time.Now())
	a = find(hub.Latest(), func(a Agent) bool { return a.ID == "r:support-1" })
	if a.Status != StatusExited || a.CostUSD != 0.5 {
		t.Fatalf("done report: %+v", a)
	}
	for _, bad := range []Report{{ID: ""}, {ID: "a b"}, {ID: "x", Status: "dancing"}, {ID: "x", Events: []ReportEvent{{Type: "Bad Type"}}}} {
		if err := m.Ingest(bad); err == nil {
			t.Errorf("accepted invalid report %+v", bad)
		}
	}
}

func TestRedactArgs(t *testing.T) {
	cases := map[string]string{
		"agent --api-key sk-abc123456789 --model x":      "agent --api-key [REDACTED] --model x",
		"agent --token=abcdef --v":                       "agent --token=[REDACTED] --v",
		"env ANTHROPIC_API_KEY=sk-ant-xyz claude":        "env ANTHROPIC_API_KEY=[REDACTED] claude",
		"tool ghp_abcdefghijklmnop":                      "tool [REDACTED]",
		"claude --resume 0f8e2b5c-1111-4222-8333-944455": "claude --resume 0f8e2b5c-1111-4222-8333-944455",
	}
	for in, want := range cases {
		if got := RedactArgs(strings.Fields(in)); got != want {
			t.Errorf("RedactArgs(%q)=%q want %q", in, got, want)
		}
	}
}

// With a platform whose start identity is unix-seconds*100 (macOS, boot time =
// the epoch), the start time must still come out right: a naive
// ticks*time.Second overflows int64 and yields a date in 1968.
func TestStartTimeDoesNotOverflow(t *testing.T) {
	m, _ := newTestMonitor(t, t.TempDir())
	m.bootTime = time.Unix(0, 0)
	want := time.Date(2026, 12, 6, 18, 2, 11, 0, time.UTC)
	if got := m.startTime(uint64(want.Unix()) * 100); !got.Equal(want) {
		t.Fatalf("startTime = %v, want %v", got, want)
	}
	if got := m.startTime(150); !got.Equal(time.Unix(1, 500_000_000)) {
		t.Fatalf("sub-second remainder lost: %v", got)
	}
}

// A platform with no process discovery (Windows today): the daemon must still
// run, tell the user why nothing is discovered, and keep the report API working.
func TestNoProcessDiscoveryPlatform(t *testing.T) {
	hub := NewHub(100)
	m, err := New(Options{
		Sys: sysproc.NewUnsupported("no process discovery here"), Home: t.TempDir(), Interval: time.Second,
		Classifier: classify.New(nil), Prices: pricing.NewTable(nil),
		ExitedRetention: time.Minute, ReportTimeout: time.Minute, Hub: hub,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	// A declared PID cannot be verified without process access, so it is dropped
	// rather than trusted (a kill button for an unverified pid would be unsafe).
	if err := m.Ingest(Report{ID: "svc-1", Name: "Service", Status: "active", PID: os.Getpid(), Model: "claude-haiku-4-5"}); err != nil {
		t.Fatal(err)
	}
	m.Tick(time.Now())
	st := hub.Latest()
	if len(st.Warnings) == 0 || st.Warnings[0] != "no process discovery here" {
		t.Fatalf("limitation not surfaced: %v", st.Warnings)
	}
	a := find(st, func(a Agent) bool { return a.ID == "r:svc-1" })
	if a == nil || a.PID != 0 || len(a.Controls) != 0 {
		t.Fatalf("report agent must appear with no pid and no controls: %+v", a)
	}
	for _, x := range st.Agents {
		if x.Source == "process" {
			t.Fatalf("a process-backed agent appeared: %+v", x)
		}
	}
	if err := m.Control("r:svc-1", ActKill, true); err == nil {
		t.Fatal("control must be refused for an agent with no verified process")
	}
}

func TestOnReportSample(t *testing.T) {
	var got []ReportSample
	m, err := New(Options{Hub: NewHub(10), Prices: pricing.NewTable(nil), Home: t.TempDir(),
		Classifier: classify.New(nil), OnReport: func(s ReportSample) { got = append(got, s) }})
	if err != nil {
		t.Fatal(err)
	}
	must := func(r Report) {
		t.Helper()
		if err := m.Ingest(r); err != nil {
			t.Fatal(err)
		}
	}
	must(Report{ID: "a", Model: "claude-haiku-4-5", PID: os.Getpid(), Usage: &ReportUsage{Input: 5}})
	must(Report{ID: "a"}) // status only: model is remembered, no usage is implied
	if err := m.Ingest(Report{ID: "bad id"}); err == nil || len(got) != 2 {
		t.Fatalf("rejected report reached the hook: err=%v n=%d", err, len(got))
	}
	if got[0].ID != "a" || got[0].Usage == nil || got[0].Usage.Input != 5 || got[0].Cost != nil {
		t.Fatalf("first: %+v", got[0])
	}
	if runtime.GOOS != "windows" && got[0].Run == "" {
		t.Fatal("no run identity for a live pid")
	}
	if got[1].Usage != nil || got[1].Model != "claude-haiku-4-5" {
		t.Fatalf("second: %+v", got[1])
	}
}
