// Package pricing converts token usage into USD.
//
// Defaults were taken from https://platform.claude.com/docs/en/about-claude/pricing
// on 2026-12-05 (standard, global-endpoint, non-batch rates). Prices change:
// override or extend them in the config file. Models with no entry are
// reported as unpriced rather than guessed.
package pricing

import (
	"regexp"
	"strings"
)

// Price is USD per million tokens.
type Price struct {
	Input        float64 `json:"input"`
	Output       float64 `json:"output"`
	CacheWrite5m float64 `json:"cache_write_5m"`
	CacheWrite1h float64 `json:"cache_write_1h"`
	CacheRead    float64 `json:"cache_read"`
	// LongThreshold, if >0, switches to Long when a single request's prompt
	// (input + cache reads + cache writes) exceeds it.
	LongThreshold int64  `json:"long_threshold,omitempty"`
	Long          *Price `json:"long,omitempty"`
}

// Usage of a single request (or a cumulative total, for unpriced sources).
type Usage struct {
	Input        int64 `json:"input"`
	Output       int64 `json:"output"`
	CacheWrite5m int64 `json:"cache_write_5m"`
	CacheWrite1h int64 `json:"cache_write_1h"`
	CacheRead    int64 `json:"cache_read"`
	Reasoning    int64 `json:"reasoning,omitempty"` // informational; already inside Output for OpenAI
}

// Add accumulates u2 into u.
func (u *Usage) Add(u2 Usage) {
	u.Input += u2.Input
	u.Output += u2.Output
	u.CacheWrite5m += u2.CacheWrite5m
	u.CacheWrite1h += u2.CacheWrite1h
	u.CacheRead += u2.CacheRead
	u.Reasoning += u2.Reasoning
}

// Sub returns u - u2.
func (u Usage) Sub(u2 Usage) Usage {
	return Usage{
		Input: u.Input - u2.Input, Output: u.Output - u2.Output,
		CacheWrite5m: u.CacheWrite5m - u2.CacheWrite5m, CacheWrite1h: u.CacheWrite1h - u2.CacheWrite1h,
		CacheRead: u.CacheRead - u2.CacheRead, Reasoning: u.Reasoning - u2.Reasoning,
	}
}

// Max returns the element-wise maximum.
func (u Usage) Max(u2 Usage) Usage {
	m := func(a, b int64) int64 {
		if a > b {
			return a
		}
		return b
	}
	return Usage{
		Input: m(u.Input, u2.Input), Output: m(u.Output, u2.Output),
		CacheWrite5m: m(u.CacheWrite5m, u2.CacheWrite5m), CacheWrite1h: m(u.CacheWrite1h, u2.CacheWrite1h),
		CacheRead: m(u.CacheRead, u2.CacheRead), Reasoning: m(u.Reasoning, u2.Reasoning),
	}
}

// Total tokens, excluding Reasoning (counted within Output).
func (u Usage) Total() int64 {
	return u.Input + u.Output + u.CacheWrite5m + u.CacheWrite1h + u.CacheRead
}

// DefaultTable lists Anthropic API list prices. Keys are model-id prefixes.
func DefaultTable() map[string]Price {
	p := func(in, w5, w1, hit, out float64) Price {
		return Price{Input: in, CacheWrite5m: w5, CacheWrite1h: w1, CacheRead: hit, Output: out}
	}
	haiku55 := p(0.10, 0.125, 0.20, 0.01, 0.50)
	long := p(0.50, 0.625, 1.00, 0.05, 2.50)
	haiku55.LongThreshold, haiku55.Long = 100_000, &long
	return map[string]Price{
		"claude-fable-5-2":  p(8, 10, 16, 0.20, 40),
		"claude-mythos-5-2": p(8, 10, 16, 0.20, 40),
		"claude-fable-5-1":  p(10, 12.5, 20, 0.25, 50),
		"claude-mythos-5-1": p(10, 12.5, 20, 0.25, 50),
		"claude-fable-5":    p(10, 12.5, 20, 1, 50),
		"claude-mythos-5":   p(10, 12.5, 20, 1, 50),
		"claude-opus-5-5":   p(4, 5, 8, 0.20, 20),
		"claude-opus-5":     p(5, 6.25, 10, 0.50, 25),
		"claude-opus-4-8":   p(5, 6.25, 10, 0.50, 25),
		"claude-opus-4-7":   p(5, 6.25, 10, 0.50, 25),
		"claude-opus-4-6":   p(5, 6.25, 10, 0.50, 25),
		"claude-opus-4-5":   p(5, 6.25, 10, 0.50, 25),
		"claude-opus-4-1":   p(15, 18.75, 30, 1.50, 75),
		"claude-opus-4":     p(15, 18.75, 30, 1.50, 75),
		"claude-sonnet-5-5": p(2, 2.5, 4, 0.10, 10),
		"claude-sonnet-5":   p(2, 2.5, 4, 0.20, 10),
		"claude-sonnet-4-6": p(3, 3.75, 6, 0.30, 15),
		"claude-sonnet-4-5": p(3, 3.75, 6, 0.30, 15),
		"claude-sonnet-4":   p(3, 3.75, 6, 0.30, 15),
		"claude-haiku-5-5":  haiku55,
		"claude-haiku-4-5":  p(1, 1.25, 2, 0.10, 5),
	}
}

// Table resolves model ids to prices by longest matching prefix.
type Table struct{ m map[string]Price }

// NewTable merges overrides on top of defaults.
func NewTable(overrides map[string]Price) *Table {
	m := DefaultTable()
	for k, v := range overrides {
		m[strings.ToLower(k)] = v
	}
	return &Table{m: m}
}

var dateSuffix = regexp.MustCompile(`-\d{8}$`)

// Normalize lowercases, drops provider prefixes ("anthropic/", "us.anthropic.")
// and dated / context suffixes ("-20250929", "[1m]").
func Normalize(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndexByte(m, '/'); i >= 0 {
		m = m[i+1:]
	}
	if i := strings.Index(m, "claude-"); i > 0 { // bedrock: us.anthropic.claude-...
		m = m[i:]
	}
	if i := strings.IndexByte(m, '['); i >= 0 {
		m = m[:i]
	}
	m = strings.TrimSuffix(m, "-v1:0")
	return dateSuffix.ReplaceAllString(m, "")
}

// Lookup returns the price for model, matching whole dash-separated segments.
func (t *Table) Lookup(model string) (Price, bool) {
	m := Normalize(model)
	best, bestLen := Price{}, -1
	for k, v := range t.m {
		if (m == k || strings.HasPrefix(m, k+"-")) && len(k) > bestLen {
			best, bestLen = v, len(k)
		}
	}
	return best, bestLen >= 0
}

// Cost of one request. ok=false when the model is unknown.
func (t *Table) Cost(model string, u Usage) (usd float64, ok bool) {
	p, ok := t.Lookup(model)
	if !ok {
		return 0, false
	}
	if p.LongThreshold > 0 && p.Long != nil &&
		u.Input+u.CacheRead+u.CacheWrite5m+u.CacheWrite1h > p.LongThreshold {
		p = *p.Long
	}
	const m = 1e6
	return float64(u.Input)*p.Input/m + float64(u.Output)*p.Output/m +
		float64(u.CacheWrite5m)*p.CacheWrite5m/m + float64(u.CacheWrite1h)*p.CacheWrite1h/m +
		float64(u.CacheRead)*p.CacheRead/m, true
}
