package transcript

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"time"

	"github.com/ntkumar/agentctl/internal/pricing"
)

// History support: extract per-request usage from whole transcript files, for
// day/week/month reporting. It reuses the live parsers (same JSON decoding, same
// Claude dedupe and cost rule) rather than reading the formats a second time.

// Obs is one usage-bearing Claude line, before deduplication. The same response
// is logged several times (and again in resumed sessions and sub-agent files),
// so Obs values from many files must be replayed together with ReplayClaude.
type Obs struct {
	Key   string // message.id|requestId; empty when the line carries neither
	Time  time.Time
	Model string
	Usage pricing.Usage
}

// Record is the usage of one request, ready to be bucketed by time.
type Record struct {
	Time     time.Time
	Model    string
	Usage    pricing.Usage
	CostUSD  float64
	Priced   bool // false when the model has no price entry; CostUSD is then 0
	Requests int
}

// maxHistoryLine bounds how large a single line is considered. Longer lines
// (huge base64 tool results) are skipped, not fatal.
const maxHistoryLine = 8 << 20

// ParseUsageFile reads one transcript. For Claude files it returns the raw
// observations; for Codex files, where usage is a per-file running total, it
// returns finished records.
func ParseUsageFile(path, format string, prices *pricing.Table) (obs []Obs, recs []Record, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()

	var parser lineParser
	var keep func([]byte) bool
	switch format {
	case "claude":
		cp := newClaudeParser(prices)
		cp.collect = func(o Obs) { obs = append(obs, o) }
		parser = cp
		keep = func(b []byte) bool { return bytes.Contains(b, []byte(`"usage"`)) }
	case "codex":
		xp := newCodexParser(prices)
		xp.collect = func(r Record) { recs = append(recs, r) }
		parser = xp
		// turn_context and session_meta carry the model and id the token counts need.
		keep = func(b []byte) bool {
			return bytes.Contains(b, []byte("token_count")) || bytes.Contains(b, []byte("turn_context"))
		}
	default:
		return nil, nil, errors.New("transcript: unknown format " + format)
	}

	var sess Session
	noEmit := func(Event) {}
	r := bufio.NewReaderSize(f, 256<<10)
	var long []byte
	for {
		line, rerr := r.ReadSlice('\n')
		switch {
		case errors.Is(rerr, bufio.ErrBufferFull):
			// A long line: keep reading it in pieces, up to the cap.
			long = append(long[:0], line...)
			for errors.Is(rerr, bufio.ErrBufferFull) && len(long) <= maxHistoryLine {
				line, rerr = r.ReadSlice('\n')
				long = append(long, line...)
			}
			for errors.Is(rerr, bufio.ErrBufferFull) { // over the cap: discard the rest
				_, rerr = r.ReadSlice('\n')
			}
			if len(long) <= maxHistoryLine && keep(long) {
				parser.parse(bytes.TrimSpace(long), &sess, noEmit)
			}
		case len(line) > 0:
			if keep(line) {
				parser.parse(bytes.TrimSpace(line), &sess, noEmit)
			}
		}
		if rerr != nil && !errors.Is(rerr, bufio.ErrBufferFull) {
			if errors.Is(rerr, io.EOF) {
				return obs, recs, nil
			}
			return obs, recs, rerr
		}
	}
}

// ReplayClaude deduplicates observations across all the given files (in the
// order given, so pass older files first) and returns one Record per usage
// increase, attributed to the time of the line that carried it.
func ReplayClaude(prices *pricing.Table, files ...[]Obs) []Record {
	seen := map[string]seenUsage{}
	var out []Record
	for _, obs := range files {
		for _, o := range obs {
			if o.Model == "<synthetic>" {
				continue
			}
			st := applyClaudeUsage(prices, seen, o.Key, o.Model, o.Usage)
			if st.delta.Total() == 0 && !st.newReq {
				continue
			}
			rec := Record{Time: o.Time, Model: o.Model, Usage: st.delta, CostUSD: st.cost, Priced: st.priced}
			if st.newReq {
				rec.Requests = 1
			}
			out = append(out, rec)
		}
	}
	return out
}
