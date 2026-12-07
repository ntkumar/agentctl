package server

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ntkumar/agentctl/internal/classify"
	"github.com/ntkumar/agentctl/internal/monitor"
	"github.com/ntkumar/agentctl/internal/pricing"
	"github.com/ntkumar/agentctl/internal/usage"
)

const tok = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func setup(t *testing.T) (*httptest.Server, *monitor.Monitor) {
	t.Helper()
	hub := monitor.NewHub(100)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	m, err := monitor.New(monitor.Options{Home: t.TempDir(), Interval: time.Second, Classifier: classify.New(nil),
		Prices: pricing.NewTable(nil), ExitedRetention: time.Minute, ReportTimeout: time.Minute, Hub: hub, Log: log})
	if err != nil {
		t.Fatal(err)
	}
	m.Tick(time.Now())
	ui := fstest.MapFS{"index.html": {Data: []byte("<!DOCTYPE html>ui")}, "app.js": {Data: []byte("1")}, "style.css": {Data: []byte("")}}
	ts := httptest.NewServer(New(m, hub, tok, ui, log).Handler())
	t.Cleanup(ts.Close)
	return ts, m
}

func do(t *testing.T, method, url, host, auth, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	if host != "" {
		req.Host = host
	}
	if auth != "" {
		req.Header.Set("Authorization", "Bearer "+auth)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	return res
}

func TestAuthAndHostGuard(t *testing.T) {
	ts, _ := setup(t)
	cases := []struct {
		name, path, host, auth string
		want                   int
	}{
		{"ui is public", "/", "", "", 200},
		{"no token", "/api/v1/state", "", "", 401},
		{"wrong token", "/api/v1/state", "", strings.Repeat("0", 64), 401},
		{"ok", "/api/v1/state", "", tok, 200},
		{"usage needs a token", "/api/v1/usage", "", "", 401},
		{"usage rejects foreign host", "/api/v1/usage", "evil.example:7777", tok, 403},
		{"localhost host", "/api/v1/state", "localhost:7777", tok, 200},
		{"rebinding host", "/api/v1/state", "evil.example:7777", tok, 403},
		{"rebinding host ui", "/", "attacker.test", "", 403},
		{"unknown static", "/etc/passwd", "", "", 404},
		{"query token not accepted outside stream", "/api/v1/state?token=" + tok, "", "", 401},
	}
	for _, c := range cases {
		res := do(t, "GET", ts.URL+c.path, c.host, c.auth, "")
		if res.StatusCode != c.want {
			t.Errorf("%s: got %d want %d", c.name, res.StatusCode, c.want)
		}
	}
	res := do(t, "GET", ts.URL+"/", "", "", "")
	if csp := res.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") || res.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("headers: %v", res.Header)
	}
}

func TestUsageEndpoint(t *testing.T) {
	ts, _ := setup(t) // no tracker configured
	if res := do(t, "GET", ts.URL+"/api/v1/usage", "", tok, ""); res.StatusCode != 503 {
		t.Fatalf("without a tracker: %d", res.StatusCode)
	}

	home := t.TempDir()
	dir := filepath.Join(home, ".claude", "projects", "p")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	day := time.Now().Format("2006-01-02")
	line := `{"type":"assistant","timestamp":"` + time.Now().UTC().Format(time.RFC3339) + `","requestId":"r","message":{"id":"m","role":"assistant","model":"claude-opus-4-5","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":1000,"output_tokens":100}}}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "s.jsonl"), []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	hub := monitor.NewHub(100)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	m, err := monitor.New(monitor.Options{Home: home, Interval: time.Second, Classifier: classify.New(nil),
		Prices: pricing.NewTable(nil), ExitedRetention: time.Minute, ReportTimeout: time.Minute, Hub: hub, Log: log})
	if err != nil {
		t.Fatal(err)
	}
	tr := usage.New(usage.Options{Home: home, Prices: pricing.NewTable(nil)})
	tr.Scan()
	api := New(m, hub, tok, fstest.MapFS{"index.html": {Data: []byte("x")}}, log)
	api.SetUsage(tr)
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)

	res := do(t, "GET", srv.URL+"/api/v1/usage?days=7", "", tok, "")
	var rep usage.Report
	if err := json.NewDecoder(res.Body).Decode(&rep); err != nil || res.StatusCode != 200 {
		t.Fatalf("status %d err %v", res.StatusCode, err)
	}
	if len(rep.Rows) != 1 || rep.Rows[0].Date != day || rep.Rows[0].Usage.Input != 1000 || rep.Rows[0].Model != "claude-opus-4-5" {
		t.Fatalf("report: %+v", rep)
	}
	var hourly usage.Report
	if err := json.NewDecoder(do(t, "GET", srv.URL+"/api/v1/usage?hours=24", "", tok, "").Body).Decode(&hourly); err != nil {
		t.Fatal(err)
	}
	if len(hourly.Hours) != 24 || len(hourly.Rows) != 1 || hourly.Rows[0].Hour == "" {
		t.Fatalf("hourly report: %+v", hourly)
	}
	for _, bad := range []string{"days=-1", "days=abc", "days=99999", "days=1.5", "hours=0", "hours=25", "hours=x", "hours=24&days=7"} {
		if res := do(t, "GET", srv.URL+"/api/v1/usage?"+bad, "", tok, ""); res.StatusCode != 400 {
			t.Errorf("%s: got %d want 400", bad, res.StatusCode)
		}
	}
	if res := do(t, "GET", srv.URL+"/api/v1/usage?days=0", "", tok, ""); res.StatusCode != 200 {
		t.Errorf("days=0 (all time): %d", res.StatusCode)
	}
}

func TestReportAndControlEndpoints(t *testing.T) {
	ts, _ := setup(t)
	res := do(t, "POST", ts.URL+"/api/v1/report", "", tok, `{"id":"w1","name":"Worker","status":"active","usage":{"input_tokens":10}}`)
	if res.StatusCode != 204 {
		b, _ := io.ReadAll(res.Body)
		t.Fatalf("report: %d %s", res.StatusCode, b)
	}
	for body, want := range map[string]int{
		`{"id":"w1","bogus":1}`:     400, // unknown field
		`{"id":"has space"}`:        400,
		`{"id":"w1"} {"id":"w2"}`:   400, // trailing data
		`{"id":"w1","status":"no"}`: 400,
	} {
		if res := do(t, "POST", ts.URL+"/api/v1/report", "", tok, body); res.StatusCode != want {
			t.Errorf("%s: got %d want %d", body, res.StatusCode, want)
		}
	}
	if res := do(t, "POST", ts.URL+"/api/v1/agents/nope/control", "", tok, `{"action":"kill"}`); res.StatusCode != 404 {
		t.Errorf("control unknown: %d", res.StatusCode)
	}
	if res := do(t, "POST", ts.URL+"/api/v1/agents/r:w1/control", "", tok, `{"action":"kill"}`); res.StatusCode != 403 {
		t.Errorf("control without pid: %d", res.StatusCode)
	}
	if res := do(t, "POST", ts.URL+"/api/v1/agents/r:w1/control", "", "", `{"action":"kill"}`); res.StatusCode != 401 {
		t.Errorf("control without token: %d", res.StatusCode)
	}
}

func TestStream(t *testing.T) {
	ts, m := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+"/api/v1/stream?token="+tok, nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream: %d %s", res.StatusCode, res.Header.Get("Content-Type"))
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = m.Ingest(monitor.Report{ID: "s1", Events: []monitor.ReportEvent{{Type: "tool", Summary: "hello-stream"}}})
	}()
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 1<<20), 4<<20)
	var sawState, sawEvent bool
	for sc.Scan() && (!sawState || !sawEvent) {
		line := sc.Text()
		if line == "event: state" {
			sawState = true
		}
		if strings.HasPrefix(line, "data: ") && strings.Contains(line, "hello-stream") {
			var e monitor.Event
			if err := json.Unmarshal([]byte(line[6:]), &e); err != nil || e.AgentID != "r:s1" {
				t.Fatalf("bad event %q: %v", line, err)
			}
			sawEvent = true
		}
	}
	if !sawState || !sawEvent {
		t.Fatalf("state=%v event=%v", sawState, sawEvent)
	}
}
