package transcript

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/ntkumar/agentctl/internal/pricing"
)

// Codex CLI writes rollout files to $CODEX_HOME/sessions/YYYY/MM/DD/
// rollout-<ts>-<uuid>.jsonl. Each line is {"timestamp","type","payload"}.
// Token usage arrives as cumulative totals in event_msg/token_count, so it
// is assigned, not summed. OpenAI semantics: cached_input_tokens is a subset
// of input_tokens and reasoning tokens are a subset of output tokens.
// Unknown line types are ignored so format drift degrades gracefully.

type codexLine struct {
	Timestamp time.Time       `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

type codexPayload struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Cwd       string          `json:"cwd"`
	Model     string          `json:"model"`
	Role      string          `json:"role"`
	Name      string          `json:"name"`
	Arguments string          `json:"arguments"`
	Input     string          `json:"input"`
	Message   string          `json:"message"`
	Action    json.RawMessage `json:"action"`
	Info      *struct {
		Total struct {
			Input     int64 `json:"input_tokens"`
			Cached    int64 `json:"cached_input_tokens"`
			Output    int64 `json:"output_tokens"`
			Reasoning int64 `json:"reasoning_output_tokens"`
		} `json:"total_token_usage"`
	} `json:"info"`
}

type codexParser struct {
	prices *pricing.Table
	// collect, when set, receives the usage added by each token_count line.
	collect func(Record)
}

func newCodexParser(p *pricing.Table) *codexParser { return &codexParser{prices: p} }

func (p *codexParser) reset() {}

func (p *codexParser) parse(line []byte, s *Session, emit func(Event)) {
	var l codexLine
	if json.Unmarshal(line, &l) != nil || len(l.Payload) == 0 {
		return
	}
	var pl codexPayload
	if json.Unmarshal(l.Payload, &pl) != nil {
		return
	}
	ts := l.Timestamp
	if !ts.IsZero() && ts.After(s.LastEventAt) {
		s.LastEventAt = ts
	}
	switch l.Type {
	case "session_meta":
		if pl.ID != "" {
			s.ID = pl.ID
		}
	case "turn_context":
		if pl.Model != "" {
			s.Model = pl.Model
			p.reprice(s)
		}
	case "event_msg":
		switch pl.Type {
		case "token_count":
			if pl.Info != nil {
				t := pl.Info.Total
				next := pricing.Usage{Input: t.Input - t.Cached, CacheRead: t.Cached, Output: t.Output, Reasoning: t.Reasoning}
				if p.collect != nil {
					p.record(s, next, ts)
				}
				s.Usage = next
				s.Requests++
				p.reprice(s)
			}
		case "user_message":
			if m := strings.TrimSpace(pl.Message); m != "" {
				s.LastRole = RoleUser
				emit(Event{Time: ts, Type: "prompt", Summary: truncate(m, 200)})
			}
		case "agent_message":
			if m := strings.TrimSpace(pl.Message); m != "" {
				emit(Event{Time: ts, Type: "message", Summary: truncate(m, 160)})
			}
		case "task_complete":
			s.LastRole = RoleAssistantText
		case "error", "stream_error":
			emit(Event{Time: ts, Type: "error", Summary: truncate(pl.Message, 200)})
		}
	case "response_item":
		switch pl.Type {
		case "function_call", "custom_tool_call":
			args := pl.Arguments
			if args == "" {
				args = pl.Input
			}
			s.LastRole = RoleAssistantTool
			emit(Event{Time: ts, Type: "tool", Summary: summarizeTool(pl.Name, json.RawMessage(jsonOrString(args)))})
		case "local_shell_call":
			s.LastRole = RoleAssistantTool
			emit(Event{Time: ts, Type: "tool", Summary: summarizeTool("shell", pl.Action)})
		case "function_call_output", "custom_tool_call_output", "local_shell_call_output":
			s.LastRole = RoleToolResult
		case "message":
			if pl.Role == "assistant" && s.LastRole != RoleAssistantTool {
				s.LastRole = RoleAssistantText
			}
		}
	}
}

// record reports what a token_count line added to the running total. Repeated
// totals add nothing; a total that went down means the counter restarted.
func (p *codexParser) record(s *Session, next pricing.Usage, ts time.Time) {
	delta := next.Sub(s.Usage)
	if delta.Input < 0 || delta.Output < 0 || delta.CacheRead < 0 {
		delta = next
	}
	if delta.Total() == 0 {
		return
	}
	r := Record{Time: ts, Model: s.Model, Usage: delta, Requests: 1}
	if s.Model != "" {
		if c, ok := p.prices.Cost(s.Model, delta); ok {
			r.CostUSD, r.Priced = c, true
		}
	}
	p.collect(r)
}

func (p *codexParser) reprice(s *Session) {
	if s.Model == "" {
		s.Unpriced = s.Usage.Total() > 0
		return
	}
	if c, ok := p.prices.Cost(s.Model, s.Usage); ok {
		s.CostUSD, s.Unpriced = c, false
	} else {
		s.CostUSD, s.Unpriced = 0, s.Usage.Total() > 0
	}
}

// jsonOrString returns s if it is a JSON object, else a JSON object
// {"command": s} so summarizeTool can still show it.
func jsonOrString(s string) string {
	if strings.HasPrefix(strings.TrimSpace(s), "{") && json.Valid([]byte(s)) {
		return s
	}
	b, _ := json.Marshal(map[string]string{"command": s})
	return string(b)
}
