// Package classify decides which processes are coding agents or MCP servers.
//
// Matching is done against "program tokens": argv[0], plus the script or
// module that an interpreter (node, bun, python, ...) was asked to run. This
// avoids matching on arbitrary arguments (e.g. `vim claude.md`).
package classify

import (
	"path/filepath"
	"regexp"
	"strings"
)

// Kind of a classified process.
const (
	KindAgent = "agent"
	KindMCP   = "mcp"
)

// Rule matches a process to a named agent.
type Rule struct {
	Name string `json:"name"`
	// Programs are exact basenames compared against program tokens
	// (".js", ".mjs", ".cjs", ".py" suffixes are stripped first).
	Programs []string `json:"programs,omitempty"`
	// PathContains are substrings matched against full program tokens,
	// e.g. "@anthropic-ai/claude-code" for npm installs.
	PathContains []string `json:"path_contains,omitempty"`
	// RequireArgsAny, if set, requires at least one of these strings to be a
	// whole argv element (after argv[0]). Used to disambiguate names that
	// collide with unrelated tools.
	RequireArgsAny []string `json:"require_args_any,omitempty"`
	// Transcript selects a transcript reader: "claude", "codex" or "".
	Transcript string `json:"transcript,omitempty"`
}

// DefaultRules covers the common coding-agent CLIs. Extend via config.
func DefaultRules() []Rule {
	return []Rule{
		{Name: "Claude Code", Programs: []string{"claude"}, PathContains: []string{"@anthropic-ai/claude-code", "/claude/versions/"}, Transcript: "claude"},
		{Name: "Codex CLI", Programs: []string{"codex"}, PathContains: []string{"@openai/codex"}, Transcript: "codex"},
		{Name: "Gemini CLI", Programs: []string{"gemini"}, PathContains: []string{"@google/gemini-cli"}},
		{Name: "Qwen Code", Programs: []string{"qwen"}, PathContains: []string{"@qwen-code/qwen-code"}},
		{Name: "GitHub Copilot CLI", PathContains: []string{"@github/copilot"}},
		{Name: "Aider", Programs: []string{"aider"}},
		{Name: "Cursor Agent", Programs: []string{"cursor-agent"}},
		{Name: "OpenCode", Programs: []string{"opencode"}, PathContains: []string{"opencode-ai"}},
		{Name: "Amp", PathContains: []string{"@sourcegraph/amp"}},
		// pressly/goose (DB migrations) shares the binary name.
		{Name: "Goose", Programs: []string{"goose"}, RequireArgsAny: []string{"session", "run", "web"}},
	}
}

var interpreters = map[string]bool{
	"node": true, "nodejs": true, "bun": true, "deno": true, "tsx": true, "ts-node": true,
	"python": true, "python3": true, "pypy3": true, "uv": true, "uvx": true, "npx": true,
	"pnpm": true, "pnpx": true, "bunx": true, "pipx": true,
}

var pythonVersioned = regexp.MustCompile(`^python3\.\d+$`)

// ProgramTokens returns argv[0] and, for interpreters, the first non-flag
// argument (or the module after -m / the target after `uv run`, `npx`, ...).
func ProgramTokens(argv []string) []string {
	if len(argv) == 0 {
		return nil
	}
	toks := []string{argv[0]}
	base := filepath.Base(argv[0])
	if !interpreters[base] && !pythonVersioned.MatchString(base) {
		return toks
	}
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		switch {
		case a == "-m" && i+1 < len(argv):
			return append(toks, argv[i+1])
		case a == "run" || a == "exec" || a == "x" || a == "tool" || a == "--":
			continue // uv run X, pnpm exec X, bun x X
		case strings.HasPrefix(a, "-"):
			// Flags with separate values (e.g. node --require x) are rare for
			// agent launches; skipping only the flag keeps this simple.
			continue
		default:
			return append(toks, a)
		}
	}
	return toks
}

func stripExt(s string) string {
	for _, ext := range []string{".js", ".mjs", ".cjs", ".py", ".exe"} {
		if strings.HasSuffix(s, ext) {
			return strings.TrimSuffix(s, ext)
		}
	}
	return s
}

// mcpServeArgs marks an agent binary acting as an MCP server
// (`claude mcp serve`, `codex mcp-server`, `codex mcp serve`).
func isMCPServeInvocation(argv []string) bool {
	for i := 1; i < len(argv); i++ {
		switch argv[i] {
		case "mcp-server", "--mcp":
			return true
		case "mcp":
			if i+1 < len(argv) && argv[i+1] == "serve" {
				return true
			}
		}
	}
	return false
}

var mcpPattern = regexp.MustCompile(`(?i)(^|[/@_.\-])(mcp|fastmcp)([/_.\-@]|$)|modelcontextprotocol`)

// Result of classifying one process.
type Result struct {
	Kind       string
	Name       string
	Transcript string
}

// Classifier is safe for concurrent use after construction.
type Classifier struct {
	rules []Rule
}

// New builds a classifier; extra rules take precedence over defaults.
func New(extra []Rule) *Classifier {
	rules := append(append([]Rule{}, extra...), DefaultRules()...)
	return &Classifier{rules: rules}
}

// IsClaudeDaemon reports whether argv is Claude Code's background daemon
// (`claude daemon run`). It is not an agent itself. The sessions it hosts are
// separate from the one that happened to start it, and outlive it.
func IsClaudeDaemon(argv []string) bool {
	toks := ProgramTokens(argv)
	n := len(toks) // the subcommand follows the program (and script) tokens
	if n == 0 || len(argv) < n+2 || argv[n] != "daemon" || argv[n+1] != "run" {
		return false
	}
	claude := DefaultRules()[0]
	return claude.matches(toks, argv)
}

// isClaudeHelper reports whether argv is one of the processes the daemon keeps
// around its sessions. They retitle themselves "claude bg-...", which reaches us
// as one element from /proc and as two words from ps.
func isClaudeHelper(argv []string) bool {
	title := argv[0]
	if len(argv) > 1 {
		title += " " + argv[1]
	}
	return strings.HasPrefix(title, "claude bg-pty-host") || strings.HasPrefix(title, "claude bg-spare")
}

// Classify returns nil if the process is neither an agent nor an MCP server.
func (c *Classifier) Classify(argv []string) *Result {
	toks := ProgramTokens(argv)
	if len(toks) == 0 || IsClaudeDaemon(argv) || isClaudeHelper(argv) {
		return nil
	}
	for _, r := range c.rules {
		if !r.matches(toks, argv) {
			continue
		}
		if isMCPServeInvocation(argv) {
			return &Result{Kind: KindMCP, Name: r.Name + " (mcp serve)"}
		}
		return &Result{Kind: KindAgent, Name: r.Name, Transcript: r.Transcript}
	}
	for _, t := range toks {
		if mcpPattern.MatchString(t) {
			return &Result{Kind: KindMCP, Name: mcpName(toks)}
		}
	}
	return nil
}

func (r *Rule) matches(toks, argv []string) bool {
	hit := false
	for _, t := range toks {
		b := stripExt(filepath.Base(t))
		for _, p := range r.Programs {
			if b == p {
				hit = true
			}
		}
		for _, s := range r.PathContains {
			if strings.Contains(t, s) {
				hit = true
			}
		}
	}
	if !hit || len(r.RequireArgsAny) == 0 {
		return hit
	}
	for _, a := range argv[1:] {
		for _, want := range r.RequireArgsAny {
			if a == want {
				return true
			}
		}
	}
	return false
}

// mcpName produces a readable label such as "@modelcontextprotocol/server-github".
func mcpName(toks []string) string {
	t := toks[len(toks)-1]
	if i := strings.Index(t, "node_modules/"); i >= 0 {
		rest := t[i+len("node_modules/"):]
		parts := strings.Split(rest, "/")
		if strings.HasPrefix(parts[0], "@") && len(parts) > 1 {
			return parts[0] + "/" + parts[1]
		}
		return parts[0]
	}
	if strings.HasPrefix(t, "@") && strings.Count(t, "/") == 1 { // npx @scope/pkg[@version]
		if i := strings.LastIndexByte(t, '@'); i > 0 {
			t = t[:i]
		}
		return t
	}
	return stripExt(filepath.Base(t))
}
