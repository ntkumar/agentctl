package monitor

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ntkumar/agentctl/internal/classify"
	"github.com/ntkumar/agentctl/internal/pricing"
	"github.com/ntkumar/agentctl/internal/sysproc"
)

type foreignSource struct {
	unitSource
	foreign, known *bool
}

func (s foreignSource) Cwd(int) string { return "/sandbox" }
func (s foreignSource) Environ(int) map[string]string {
	return map[string]string{"TMUX": "/tmp/tmux-test/default,1,0", "TMUX_PANE": "%7"}
}
func (s foreignSource) ForeignCwd(int) (bool, bool) { return *s.foreign, *s.known }

func TestForeignCwdGetsNoSessionOrFocus(t *testing.T) {
	home := t.TempDir()
	proj := filepath.Join(home, ".claude", "projects", "-sandbox")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	line := `{"type":"assistant","timestamp":"` + time.Now().UTC().Format(time.RFC3339) +
		`","requestId":"r1","message":{"id":"m1","role":"assistant","model":"claude-opus-4-5","content":[{"type":"text","text":"done"}],"usage":{"input_tokens":1000,"output_tokens":100}}}` + "\n"
	if err := os.WriteFile(filepath.Join(proj, "0f8e2b5c-1111-4222-8333-944455556666.jsonl"), []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}

	foreign, known := true, true
	var src sysproc.Source = foreignSource{
		unitSource: unitSource{Unsupported: &sysproc.Unsupported{}}, foreign: &foreign, known: &known,
	}
	hub := NewHub(100)
	m, err := New(Options{
		Sys: src, CgroupRoot: t.TempDir(), Home: home, Interval: time.Second,
		Classifier: classify.New([]classify.Rule{{Name: "foreignfake", Programs: []string{"unit-fake-agent"}, Transcript: "claude"}}),
		Prices:     pricing.NewTable(nil), ExitedRetention: time.Minute, ReportTimeout: time.Minute, Hub: hub,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	tick := func() Agent {
		t.Helper()
		m.Tick(time.Now())
		a := find(hub.Latest(), func(a Agent) bool { return a.Name == "foreignfake" })
		if a == nil {
			t.Fatal("agent not found")
		}
		return *a
	}
	check := func(step string, wantForeign bool) {
		t.Helper()
		a := tick()
		attached := a.Session != nil && a.Usage.Input == 1000
		cleared := a.Session == nil && a.Model == "" && a.Usage.Input == 0 && a.CostUSD == 0
		focus := a.TmuxPane == "%7" && slices.Contains(a.Controls, ActFocus)
		noFocus := a.TmuxPane == "" && !slices.Contains(a.Controls, ActFocus)
		ok := !a.ForeignCwd && attached && focus
		if wantForeign {
			ok = a.ForeignCwd && cleared && noFocus
		}
		if !ok {
			t.Errorf("%s: %+v", step, a)
		}
	}

	check("foreign", true)
	known = false
	check("unknown keeps the last answer", true)
	foreign, known = false, true
	check("same directory", false)
	foreign = true
	check("foreign again", true)
}
