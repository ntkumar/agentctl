// Package transcript incrementally reads agent session logs (JSONL) and turns
// them into token usage, cost and an activity stream.
package transcript

import (
	"bytes"
	"errors"
	"io"
	"os"
	"time"

	"github.com/ntkumar/agentctl/internal/pricing"
)

// Event is one activity item extracted from a transcript.
type Event struct {
	Time    time.Time `json:"time"`
	Type    string    `json:"type"` // prompt | tool | message | error
	Summary string    `json:"summary"`
	Sub     bool      `json:"sub,omitempty"` // emitted by a sub-agent / sidechain
}

// Last-turn markers used to infer whether an agent is waiting on the user.
const (
	RoleUser          = "user"
	RoleAssistantText = "assistant_text"
	RoleAssistantTool = "assistant_tool"
	RoleToolResult    = "tool_result"
)

// Session is the aggregate state of one transcript file.
type Session struct {
	ID          string        `json:"id"`
	Path        string        `json:"path"`
	Format      string        `json:"format"`
	Match       string        `json:"match"` // how the file was tied to the process
	Model       string        `json:"model"`
	Usage       pricing.Usage `json:"usage"`
	CostUSD     float64       `json:"cost_usd"`
	Unpriced    bool          `json:"unpriced"` // some usage had no price entry
	Requests    int           `json:"requests"`
	LastRole    string        `json:"last_role"`
	LastEventAt time.Time     `json:"last_event_at"`
}

type lineParser interface {
	parse(line []byte, s *Session, emit func(Event))
	reset()
}

// backfillKeep bounds how many historical events a newly attached transcript
// contributes to the feed.
const backfillKeep = 15

// maxLine guards against pathological lines (e.g. huge base64 tool results).
const maxLine = 16 << 20

// Tailer follows one JSONL file.
type Tailer struct {
	path       string
	offset     int64
	partial    []byte
	backfilled bool
	parser     lineParser
	sess       Session
	ident      os.FileInfo // identity of the file at offset 0
	head       []byte      // first bytes, to detect in-place rewrites
}

const headLen = 256

// rewritten reports whether the file is no longer the one consumed so far:
// a different inode, shorter than what was read, or different leading bytes.
func (t *Tailer) rewritten(f *os.File, fi os.FileInfo) bool {
	if t.offset == 0 {
		return false
	}
	if fi.Size() < t.offset || (t.ident != nil && !os.SameFile(t.ident, fi)) {
		return true
	}
	cur := make([]byte, len(t.head))
	n, _ := f.ReadAt(cur, 0)
	return !bytes.Equal(cur[:n], t.head)
}

// NewClaude follows a Claude Code transcript.
func NewClaude(path, sessionID, match string, prices *pricing.Table) *Tailer {
	return &Tailer{path: path, parser: newClaudeParser(prices),
		sess: Session{ID: sessionID, Path: path, Format: "claude", Match: match}}
}

// SkipUsageBefore keeps responses older than at out of a Claude session's
// totals. Call it before the first Poll.
func (t *Tailer) SkipUsageBefore(at time.Time) {
	if p, ok := t.parser.(*claudeParser); ok {
		p.since = at
	}
}

// NewCodex follows a Codex CLI rollout file.
func NewCodex(path, match string, prices *pricing.Table) *Tailer {
	return &Tailer{path: path, parser: newCodexParser(prices),
		sess: Session{Path: path, Format: "codex", Match: match}}
}

// Path of the followed file.
func (t *Tailer) Path() string { return t.path }

// Session returns a copy of the current aggregate.
func (t *Tailer) Session() Session { return t.sess }

// Poll reads up to maxBytes of new data and returns newly extracted events.
// On first attach the whole file is consumed (across as many polls as
// needed) but only the last backfillKeep events are returned.
func (t *Tailer) Poll(maxBytes int64) ([]Event, error) {
	f, err := os.Open(t.path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if t.rewritten(f, fi) { // truncated, replaced or rewritten: start over
		t.offset, t.partial, t.backfilled, t.ident, t.head = 0, nil, false, nil, nil
		id, match := t.sess.ID, t.sess.Match
		t.sess = Session{ID: id, Path: t.path, Format: t.sess.Format, Match: match}
		t.parser.reset()
	}
	if fi.Size() == t.offset {
		t.backfilled = true
		return nil, nil
	}
	if _, err := f.Seek(t.offset, io.SeekStart); err != nil {
		return nil, err
	}
	buf, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if t.offset == 0 {
		t.ident = fi
		t.head = append([]byte(nil), buf[:min(len(buf), headLen)]...)
	}
	t.offset += int64(len(buf))
	caughtUp := t.offset >= fi.Size()

	data := buf
	if len(t.partial) > 0 {
		data = append(t.partial, buf...)
		t.partial = nil
	}
	var events []Event
	emit := func(e Event) { events = append(events, e) }
	for len(data) > 0 {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			if len(data) <= maxLine {
				t.partial = append([]byte(nil), data...)
			}
			break
		}
		line := bytes.TrimSpace(data[:i])
		data = data[i+1:]
		if len(line) > 0 {
			t.parser.parse(line, &t.sess, emit)
		}
	}
	if !t.backfilled {
		if caughtUp {
			t.backfilled = true
		}
		if len(events) > backfillKeep {
			events = events[len(events)-backfillKeep:]
		}
	}
	return events, nil
}

func truncate(s string, n int) string {
	s = collapseSpace(s)
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func collapseSpace(s string) string {
	var b bytes.Buffer
	space := false
	for _, r := range s {
		if r == '\n' || r == '\t' || r == '\r' || r == ' ' {
			if !space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = true
			continue
		}
		space = false
		b.WriteRune(r)
	}
	return string(bytes.TrimSpace(b.Bytes()))
}
