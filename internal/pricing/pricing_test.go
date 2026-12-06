package pricing

import (
	"math"
	"testing"
)

func TestLookup(t *testing.T) {
	tb := NewTable(nil)
	cases := map[string]float64{ // model -> expected input price
		"claude-opus-4-5-20251101":                    5,
		"claude-opus-4-20250514":                      15,
		"claude-opus-4-1":                             15,
		"claude-sonnet-4-5-20250929":                  3,
		"claude-sonnet-4-6[1m]":                       3,
		"claude-opus-5-5":                             4,
		"us.anthropic.claude-haiku-4-5-20251001-v1:0": 1,
		"anthropic/claude-sonnet-5-5":                 2,
	}
	for m, want := range cases {
		p, ok := tb.Lookup(m)
		if !ok || p.Input != want {
			t.Errorf("%s: got %v,%v want input %v", m, p.Input, ok, want)
		}
	}
	for _, m := range []string{"gpt-5-codex", "claude-3-5-haiku-20241022", "claude-opus-45"} {
		if _, ok := tb.Lookup(m); ok {
			t.Errorf("%s: unexpected price", m)
		}
	}
}

func TestCostAndLongContext(t *testing.T) {
	tb := NewTable(nil)
	c, ok := tb.Cost("claude-sonnet-4-5", Usage{Input: 1_000_000, Output: 1_000_000, CacheRead: 1_000_000, CacheWrite5m: 1_000_000, CacheWrite1h: 1_000_000})
	if !ok || math.Abs(c-(3+15+0.30+3.75+6)) > 1e-9 {
		t.Fatalf("sonnet cost %v", c)
	}
	short, _ := tb.Cost("claude-haiku-5-5", Usage{Input: 100_000, Output: 1000})
	long, _ := tb.Cost("claude-haiku-5-5", Usage{Input: 90_000, CacheRead: 20_000, Output: 1000})
	if math.Abs(short-(0.01+0.0005)) > 1e-9 {
		t.Errorf("haiku short %v", short)
	}
	if math.Abs(long-(0.045+0.001+0.0025)) > 1e-9 {
		t.Errorf("haiku long %v", long)
	}
}

func TestOverride(t *testing.T) {
	tb := NewTable(map[string]Price{"GPT-5": {Input: 1.25, Output: 10, CacheRead: 0.125}})
	if c, ok := tb.Cost("gpt-5-codex", Usage{Input: 1_000_000}); !ok || c != 1.25 {
		t.Fatalf("override: %v %v", c, ok)
	}
}
