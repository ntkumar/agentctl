package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestTokenLifecycle(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "token")
	a, err := LoadOrCreateToken(p)
	if err != nil || len(a) != 64 {
		t.Fatalf("create: %q %v", a, err)
	}
	if b, err := LoadOrCreateToken(p); err != nil || b != a {
		t.Fatalf("reload: %q %v", b, err)
	}
	if runtime.GOOS == "windows" {
		return // no Unix modes: access is governed by the profile directory's ACLs
	}
	fi, _ := os.Stat(p)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %o", fi.Mode().Perm())
	}
	_ = os.Chmod(p, 0o644)
	if _, err := LoadOrCreateToken(p); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("world-readable token accepted: %v", err)
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	c, err := Load(filepath.Join(dir, "missing.json"))
	if err != nil || c.Addr != "127.0.0.1:7777" {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	p := filepath.Join(dir, "c.json")
	_ = os.WriteFile(p, []byte(`{"interval":"5s","pricing":{"gpt-5":{"input":1.25,"output":10}},"agent_rules":[{"name":"X","programs":["x"]}]}`), 0o600)
	if c, err = Load(p); err != nil || c.Interval.Seconds() != 5 || len(c.AgentRules) != 1 || c.Pricing["gpt-5"].Output != 10 {
		t.Fatalf("load: %+v %v", c, err)
	}
	_ = os.WriteFile(p, []byte(`{"intervall":"5s"}`), 0o600)
	if _, err = Load(p); err == nil {
		t.Fatal("unknown key accepted")
	}
}
