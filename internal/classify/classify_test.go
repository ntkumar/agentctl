package classify

import "testing"

func TestClassify(t *testing.T) {
	c := New(nil)
	cases := []struct {
		argv       []string
		kind, name string
	}{
		{[]string{"/opt/claude-code/bin/claude"}, KindAgent, "Claude Code"},
		{[]string{"claude", "--resume", "abc"}, KindAgent, "Claude Code"},
		{[]string{"/usr/bin/node", "/usr/lib/node_modules/@anthropic-ai/claude-code/cli.js"}, KindAgent, "Claude Code"},
		{[]string{"/opt/claude-code/bin/claude", "mcp", "serve", "--transport", "http"}, KindMCP, "Claude Code (mcp serve)"},
		{[]string{"codex", "mcp-server"}, KindMCP, "Codex CLI (mcp serve)"},
		{[]string{"/home/u/.local/bin/codex", "exec", "fix tests"}, KindAgent, "Codex CLI"},
		{[]string{"node", "--no-warnings", "/usr/lib/node_modules/@google/gemini-cli/dist/index.js"}, KindAgent, "Gemini CLI"},
		{[]string{"/usr/bin/python3.12", "-m", "aider", "--model", "sonnet"}, KindAgent, "Aider"},
		{[]string{"goose", "session"}, KindAgent, "Goose"},
		{[]string{"goose", "postgres", "dsn", "up"}, "", ""},
		{[]string{"vim", "claude.md"}, "", ""},
		{[]string{"cat", "codex"}, "", ""},
		{[]string{"npx", "-y", "@modelcontextprotocol/server-github"}, KindMCP, "@modelcontextprotocol/server-github"},
		{[]string{"node", "/home/u/.npm/_npx/1/node_modules/@modelcontextprotocol/server-filesystem/dist/index.js", "/tmp"}, KindMCP, "@modelcontextprotocol/server-filesystem"},
		{[]string{"uvx", "mcp-server-fetch"}, KindMCP, "mcp-server-fetch"},
		{[]string{"npx", "-y", "@upstash/context7-mcp@latest"}, KindMCP, "@upstash/context7-mcp"},
		{[]string{"/usr/local/bin/github-mcp-server", "stdio"}, KindMCP, "github-mcp-server"},
		{[]string{"python3", "server.py"}, "", ""},
		{[]string{"/usr/bin/mcpd"}, "", ""},
	}
	for _, tc := range cases {
		r := c.Classify(tc.argv)
		switch {
		case tc.kind == "" && r != nil:
			t.Errorf("%v: expected no match, got %+v", tc.argv, r)
		case tc.kind != "" && r == nil:
			t.Errorf("%v: expected %s/%s, got nil", tc.argv, tc.kind, tc.name)
		case r != nil && (r.Kind != tc.kind || r.Name != tc.name):
			t.Errorf("%v: got %s/%s want %s/%s", tc.argv, r.Kind, r.Name, tc.kind, tc.name)
		}
	}
}

func TestExtraRulesTakePrecedence(t *testing.T) {
	c := New([]Rule{{Name: "Support Agent", Programs: []string{"support-agent"}}})
	if r := c.Classify([]string{"/srv/bin/support-agent", "--tenant", "x"}); r == nil || r.Name != "Support Agent" {
		t.Fatalf("got %+v", r)
	}
}
