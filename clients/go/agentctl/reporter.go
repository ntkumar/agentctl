// Package agentctl is a heartbeat client for the agentctl control center.
//
//	r, err := agentctl.NewReporter(agentctl.Options{ID: "support-triage-7", Name: "Support triage",
//		Model: "claude-sonnet-5-5", Meta: map[string]string{"tenant": "acme"}})
//	if err != nil { ... }        // only fails if no token can be found
//	go r.Run(ctx)                // heartbeats until ctx is done, then sends done=true
//	r.AddUsage(agentctl.Usage{Input: 1200, Output: 340})
//	r.Event("tool", "ticket_lookup(T-1234)")
//
// Reporting never blocks or fails the caller; usage is cumulative so a lost
// heartbeat loses nothing.
package agentctl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Usage is token usage; AddUsage accumulates it.
type Usage struct {
	Input        int64 `json:"input_tokens"`
	Output       int64 `json:"output_tokens"`
	CacheRead    int64 `json:"cache_read_tokens"`
	CacheWrite5m int64 `json:"cache_write_5m_tokens"`
	CacheWrite1h int64 `json:"cache_write_1h_tokens"`
}

// Options configures a Reporter.
type Options struct {
	ID, Name, Model string
	Meta            map[string]string
	URL             string        // default $AGENTCTL_URL or http://127.0.0.1:7777
	Token           string        // default $AGENTCTL_TOKEN or the daemon's token file (~/.config/agentctl/token, %AppData%\agentctl\token on Windows)
	Interval        time.Duration // default 10s
	NoPID           bool          // don't link the report to this process
	Client          *http.Client
}

type event struct {
	Time    time.Time `json:"time"`
	Type    string    `json:"type"`
	Summary string    `json:"summary"`
}

// Reporter sends heartbeats. Methods are goroutine-safe.
type Reporter struct {
	o      Options
	mu     sync.Mutex
	usage  Usage
	cost   *float64
	events []event
	status string
	note   string
}

// NewReporter resolves defaults and the token.
func NewReporter(o Options) (*Reporter, error) {
	if o.ID == "" {
		return nil, errors.New("agentctl: ID required")
	}
	if o.URL == "" {
		o.URL = os.Getenv("AGENTCTL_URL")
	}
	if o.URL == "" {
		o.URL = "http://127.0.0.1:7777"
	}
	o.URL = strings.TrimRight(o.URL, "/")
	if o.Token == "" {
		o.Token = os.Getenv("AGENTCTL_TOKEN")
	}
	if o.Token == "" {
		dir := os.Getenv("XDG_CONFIG_HOME")
		if dir == "" && runtime.GOOS == "windows" {
			d, err := os.UserConfigDir() // %AppData%, where the daemon keeps its token on Windows
			if err != nil {
				return nil, err
			}
			dir = d
		}
		if dir == "" {
			h, err := os.UserHomeDir()
			if err != nil {
				return nil, err
			}
			dir = filepath.Join(h, ".config")
		}
		b, err := os.ReadFile(filepath.Join(dir, "agentctl", "token"))
		if err != nil {
			return nil, fmt.Errorf("agentctl: token: %w", err)
		}
		o.Token = strings.TrimSpace(string(b))
	}
	if o.Interval <= 0 {
		o.Interval = 10 * time.Second
	}
	if o.Client == nil {
		o.Client = &http.Client{Timeout: 3 * time.Second}
	}
	if o.Name == "" {
		o.Name = o.ID
	}
	return &Reporter{o: o, status: "active"}, nil
}

// AddUsage accumulates token usage.
func (r *Reporter) AddUsage(u Usage) {
	r.mu.Lock()
	r.usage.Input += u.Input
	r.usage.Output += u.Output
	r.usage.CacheRead += u.CacheRead
	r.usage.CacheWrite5m += u.CacheWrite5m
	r.usage.CacheWrite1h += u.CacheWrite1h
	r.mu.Unlock()
}

// AddCost reports cost directly (use for multi-model agents).
func (r *Reporter) AddCost(usd float64) {
	r.mu.Lock()
	c := usd
	if r.cost != nil {
		c += *r.cost
	}
	r.cost = &c
	r.mu.Unlock()
}

// Event queues an activity item (type: tool, message, error, prompt, ...).
func (r *Reporter) Event(typ, summary string) {
	if len(summary) > 300 {
		summary = summary[:300]
	}
	r.mu.Lock()
	r.events = append(r.events, event{Time: time.Now(), Type: typ, Summary: summary})
	if n := len(r.events); n > 100 {
		r.events = r.events[n-100:]
	}
	r.mu.Unlock()
}

// SetStatus sets active | waiting | idle | error.
func (r *Reporter) SetStatus(status, note string) {
	r.mu.Lock()
	r.status, r.note = status, note
	r.mu.Unlock()
}

// Flush sends one heartbeat now.
func (r *Reporter) Flush(ctx context.Context, done bool) error {
	r.mu.Lock()
	evs := r.events
	r.events = nil
	body := map[string]any{
		"id": r.o.ID, "name": r.o.Name, "status": r.status, "status_note": r.note,
		"usage": r.usage, "meta": r.o.Meta, "events": evs, "done": done,
	}
	if r.o.Model != "" {
		body["model"] = r.o.Model
	}
	if r.cost != nil {
		body["cost_usd"] = *r.cost
	}
	if !r.o.NoPID {
		body["pid"] = os.Getpid()
	}
	r.mu.Unlock()

	err := r.post(ctx, body)
	if err != nil { // requeue events for the next attempt
		r.mu.Lock()
		r.events = append(evs, r.events...)
		if n := len(r.events); n > 100 {
			r.events = r.events[n-100:]
		}
		r.mu.Unlock()
	}
	return err
}

func (r *Reporter) post(ctx context.Context, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.o.URL+"/api/v1/report", bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+r.o.Token)
	resp, err := r.o.Client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("agentctl: report: %s", resp.Status)
	}
	return nil
}

// Run heartbeats every Interval until ctx is done, then sends a final
// done=true report (with a short independent timeout).
func (r *Reporter) Run(ctx context.Context) {
	_ = r.Flush(ctx, false)
	t := time.NewTicker(r.o.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			fctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = r.Flush(fctx, true)
			cancel()
			return
		case <-t.C:
			_ = r.Flush(ctx, false)
		}
	}
}
