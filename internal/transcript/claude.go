package transcript

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/ntkumar/agentctl/internal/pricing"
)

// Claude Code writes one JSON object per line to
// ~/.claude/projects/<encoded-cwd>/<session-id>.jsonl. A single API response
// is split across several "assistant" lines (one per content block) that
// repeat the same message.id/requestId and usage, so usage is deduplicated
// per (message.id, requestId), keeping the element-wise maximum in case
// later lines carry larger (final) output counts.

type claudeUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreation            *struct {
		Ephemeral5m int64 `json:"ephemeral_5m_input_tokens"`
		Ephemeral1h int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
}

type claudeBlock struct {
	Type    string          `json:"type"`
	Text    string          `json:"text"`
	Name    string          `json:"name"`
	Input   json.RawMessage `json:"input"`
	IsError bool            `json:"is_error"`
	Content json.RawMessage `json:"content"`
}

type claudeLine struct {
	Type        string    `json:"type"`
	SessionID   string    `json:"sessionId"`
	Timestamp   time.Time `json:"timestamp"`
	RequestID   string    `json:"requestId"`
	IsSidechain bool      `json:"isSidechain"`
	IsMeta      bool      `json:"isMeta"`
	Message     *struct {
		ID      string          `json:"id"`
		Role    string          `json:"role"`
		Model   string          `json:"model"`
		Content json.RawMessage `json:"content"`
		Usage   *claudeUsage    `json:"usage"`
	} `json:"message"`
}

type claudeParser struct {
	prices      *pricing.Table
	seen        map[string]seenUsage
	lastToolKey string
	// collect, when set, receives each usage-bearing line instead of the parser
	// accounting it into the session. History scans use it so that dedupe can run
	// across files (see ReplayClaude).
	collect func(Obs)
	// since, when set, leaves older responses out of the session's totals.
	since time.Time
}

type seenUsage struct {
	model string
	u     pricing.Usage
}

func newClaudeParser(p *pricing.Table) *claudeParser {
	return &claudeParser{prices: p, seen: map[string]seenUsage{}}
}

func (p *claudeParser) reset() { p.seen, p.lastToolKey = map[string]seenUsage{}, "" }

func (u *claudeUsage) toUsage() pricing.Usage {
	out := pricing.Usage{Input: u.InputTokens, Output: u.OutputTokens, CacheRead: u.CacheReadInputTokens}
	if u.CacheCreation != nil && (u.CacheCreation.Ephemeral5m+u.CacheCreation.Ephemeral1h) > 0 {
		out.CacheWrite5m = u.CacheCreation.Ephemeral5m
		out.CacheWrite1h = u.CacheCreation.Ephemeral1h
	} else {
		out.CacheWrite5m = u.CacheCreationInputTokens
	}
	return out
}

func (p *claudeParser) parse(line []byte, s *Session, emit func(Event)) {
	var l claudeLine
	if err := json.Unmarshal(line, &l); err != nil || l.Message == nil {
		return
	}
	if l.SessionID != "" && s.ID == "" {
		s.ID = l.SessionID
	}
	ts := l.Timestamp
	if !ts.IsZero() && ts.After(s.LastEventAt) {
		s.LastEventAt = ts
	}
	switch l.Type {
	case "assistant":
		p.assistant(&l, s, ts, emit)
	case "user":
		p.user(&l, s, ts, emit)
	}
}

func (p *claudeParser) assistant(l *claudeLine, s *Session, ts time.Time, emit func(Event)) {
	m := l.Message
	if m.Model != "" && m.Model != "<synthetic>" {
		s.Model = m.Model
	}
	if m.Usage != nil && m.Model != "<synthetic>" {
		p.account(l, s)
	}
	var blocks []claudeBlock
	if json.Unmarshal(m.Content, &blocks) != nil {
		return
	}
	hasTool := false
	for _, b := range blocks {
		switch b.Type {
		case "tool_use":
			hasTool = true
			emit(Event{Time: ts, Type: "tool", Summary: summarizeTool(b.Name, b.Input), Sub: l.IsSidechain})
		case "text":
			if t := strings.TrimSpace(b.Text); t != "" {
				emit(Event{Time: ts, Type: "message", Summary: truncate(t, 160), Sub: l.IsSidechain})
			}
		}
	}
	if l.IsSidechain || len(blocks) == 0 {
		return
	}
	key := dedupeKey(l)
	switch {
	case hasTool:
		s.LastRole = RoleAssistantTool
		p.lastToolKey = key
	case s.LastRole == RoleAssistantTool && key != "" && key == p.lastToolKey:
		// A text block of the SAME response as a pending tool_use must not
		// downgrade "waiting on tool" to "waiting on user".
	default:
		s.LastRole = RoleAssistantText
	}
}

func dedupeKey(l *claudeLine) string {
	if l.Message.ID == "" && l.RequestID == "" {
		return ""
	}
	return l.Message.ID + "|" + l.RequestID
}

// usageStep is the effect of one usage-bearing line after deduplication.
type usageStep struct {
	delta  pricing.Usage
	next   pricing.Usage // deduplicated usage of the response after this line
	cost   float64       // change in cost; only meaningful when priced
	priced bool
	newReq bool // first sighting of this response
}

// applyClaudeUsage is the single rule for turning a (possibly repeated) usage
// report into a delta: usage is deduplicated per key keeping the element-wise
// maximum, and cost moves by the difference between the new and old price of
// that maximum. Both the live tailer and history scans use it.
func applyClaudeUsage(prices *pricing.Table, seen map[string]seenUsage, key, model string, u pricing.Usage) usageStep {
	prev, dup := seen[key]
	if key == "" {
		dup = false
	}
	next := u
	if dup {
		next = prev.u.Max(u)
	}
	st := usageStep{delta: next, next: next, newReq: !dup}
	if dup {
		st.delta = next.Sub(prev.u)
	}
	newCost, okNew := prices.Cost(model, next)
	oldCost := 0.0
	if dup {
		oldCost, _ = prices.Cost(prev.model, prev.u)
	}
	if okNew {
		st.cost, st.priced = newCost-oldCost, true
	}
	if key != "" {
		seen[key] = seenUsage{model: model, u: next}
	}
	return st
}

func (p *claudeParser) account(l *claudeLine, s *Session) {
	u := l.Message.Usage.toUsage()
	key := dedupeKey(l)
	if p.collect != nil {
		p.collect(Obs{Key: key, Time: l.Timestamp, Model: l.Message.Model, Usage: u})
		return
	}
	if !p.since.IsZero() && l.Timestamp.Before(p.since) {
		return
	}
	st := applyClaudeUsage(p.prices, p.seen, key, l.Message.Model, u)
	if st.newReq {
		s.Requests++
	}
	s.Usage.Add(st.delta)
	if st.priced {
		s.CostUSD += st.cost
	} else if st.next.Total() > 0 {
		s.Unpriced = true
	}
}

func (p *claudeParser) user(l *claudeLine, s *Session, ts time.Time, emit func(Event)) {
	m := l.Message
	var text string
	if json.Unmarshal(m.Content, &text) == nil {
		if l.IsMeta || l.IsSidechain {
			return
		}
		p.prompt(text, s, ts, emit)
		return
	}
	var blocks []claudeBlock
	if json.Unmarshal(m.Content, &blocks) != nil {
		return
	}
	sawResult := false
	for _, b := range blocks {
		switch b.Type {
		case "tool_result":
			sawResult = true
			if b.IsError {
				emit(Event{Time: ts, Type: "error", Summary: truncate(blockText(b.Content), 200), Sub: l.IsSidechain})
			}
		case "text":
			if !l.IsMeta && !l.IsSidechain {
				p.prompt(b.Text, s, ts, emit)
			}
		}
	}
	if sawResult && !l.IsSidechain {
		s.LastRole = RoleToolResult
	}
}

// prompt records a human turn. Claude Code logs an Esc interrupt as a user
// message "[Request interrupted by user...]"; after it the agent waits for
// input, so it is mapped to RoleAssistantText rather than RoleUser.
func (p *claudeParser) prompt(text string, s *Session, ts time.Time, emit func(Event)) {
	t := cleanPrompt(text)
	if t == "" {
		return
	}
	if strings.HasPrefix(t, "[Request interrupted by user") {
		s.LastRole = RoleAssistantText
		emit(Event{Time: ts, Type: "error", Summary: "interrupted by user"})
		return
	}
	s.LastRole = RoleUser
	emit(Event{Time: ts, Type: "prompt", Summary: truncate(t, 200)})
}

// cleanPrompt drops Claude Code's local-command wrappers and keeps slash
// command names readable.
func cleanPrompt(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "<local-command-stdout>") || strings.HasPrefix(s, "<local-command-stderr>") ||
		strings.HasPrefix(s, "Caveat:") {
		return ""
	}
	if i := strings.Index(s, "<command-name>"); i >= 0 {
		rest := s[i+len("<command-name>"):]
		if j := strings.Index(rest, "</command-name>"); j >= 0 {
			return rest[:j]
		}
	}
	return s
}

func blockText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Type == "text" {
				b.WriteString(p.Text)
				b.WriteByte(' ')
			}
		}
		return b.String()
	}
	return ""
}

// summarizeTool renders "<Tool>: <most informative argument>".
func summarizeTool(name string, input json.RawMessage) string {
	var m map[string]any
	_ = json.Unmarshal(input, &m)
	for _, k := range []string{"command", "cmd", "file_path", "path", "notebook_path", "pattern", "url", "query", "description", "prompt", "skill"} {
		v, ok := m[k]
		if !ok {
			continue
		}
		switch x := v.(type) {
		case string:
			return name + ": " + truncate(x, 160)
		case []any:
			parts := make([]string, 0, len(x))
			for _, e := range x {
				parts = append(parts, fmt.Sprint(e))
			}
			return name + ": " + truncate(strings.Join(parts, " "), 160)
		}
	}
	if len(input) > 2 && string(input) != "null" {
		return name + ": " + truncate(string(input), 120)
	}
	return name
}
