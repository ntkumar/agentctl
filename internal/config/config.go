// Package config loads agentctl settings and the API token.
package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ntkumar/agentctl/internal/classify"
	"github.com/ntkumar/agentctl/internal/netwatch"
	"github.com/ntkumar/agentctl/internal/pricing"
)

// Duration unmarshals from Go duration strings ("2s", "10m").
type Duration struct{ time.Duration }

// UnmarshalJSON implements json.Unmarshaler.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

// MarshalJSON implements json.Marshaler.
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }

// Config is the on-disk configuration. Every field is optional.
type Config struct {
	Addr     string   `json:"addr"`
	Interval Duration `json:"interval"`
	// AgentRules are tried before the built-in rules.
	AgentRules []classify.Rule `json:"agent_rules"`
	// LLMEndpoints are added to the built-in endpoint list.
	LLMEndpoints []netwatch.Endpoint `json:"llm_endpoints"`
	// LocalModelPorts maps loopback port -> label, added to the defaults.
	LocalModelPorts map[string]string `json:"local_model_ports"`
	// IgnoreComms suppresses "other LLM process" detection for these comm
	// names (browsers talk to chatgpt.com, gemini, ... legitimately).
	IgnoreComms []string `json:"ignore_comms"`
	// Pricing overrides/extends the built-in table (USD per MTok).
	Pricing map[string]pricing.Price `json:"pricing"`
	// ExitedRetention is how long exited agents stay visible.
	ExitedRetention Duration `json:"exited_retention"`
	// ReportTimeout marks reported agents stale after no heartbeat.
	ReportTimeout Duration `json:"report_timeout"`
	// OpenShell, if present, lists NVIDIA OpenShell sandboxes (Linux).
	OpenShell *OpenShell `json:"openshell,omitempty"`
}

// OpenShell says how to run the openshell CLI.
type OpenShell struct {
	CLI string `json:"cli"` // absolute path
	// Env is added to the CLI's environment: a service does not inherit what
	// is exported in a shell.
	Env      map[string]string `json:"env,omitempty"`
	Interval Duration          `json:"interval"` // default 10s, or the scan interval if longer
	// Namespace must match the sandbox_label of the gateway's Docker driver.
	Namespace string `json:"namespace,omitempty"` // default "default"
}

const openShellInterval = 10 * time.Second

func (o *OpenShell) validate(scan time.Duration) error {
	if !filepath.IsAbs(o.CLI) {
		return errors.New("openshell.cli must be the absolute path of the openshell binary")
	}
	for k := range o.Env {
		if k == "" || strings.Contains(k, "=") {
			return fmt.Errorf("openshell.env: bad variable name %q", k)
		}
	}
	if strings.ContainsRune(o.Namespace, 0) {
		return errors.New("openshell.namespace must not contain NUL")
	}
	if o.Interval.Duration == 0 {
		o.Interval.Duration = max(openShellInterval, scan)
	}
	if o.Interval.Duration < max(scan, 2*time.Second) {
		return errors.New("openshell.interval must be >= 2s and not shorter than interval")
	}
	return nil
}

// Defaults returns the built-in configuration.
func Defaults() Config {
	return Config{
		Addr:            "127.0.0.1:7777",
		Interval:        Duration{2 * time.Second},
		ExitedRetention: Duration{10 * time.Minute},
		ReportTimeout:   Duration{60 * time.Second},
		IgnoreComms: []string{
			"firefox", "firefox-bin", "chrome", "chromium", "brave", "msedge", "vivaldi-bin",
			"Isolated Web Co", "Web Content", "Socket Process", "ThreadPoolForeg", "Chrome_ChildIOT",
			// macOS: executable names, which ps reports in full.
			"Google Chrome", "Google Chrome Helper", "Brave Browser", "Brave Browser Helper",
			"Microsoft Edge", "Microsoft Edge Helper", "Arc", "Arc Helper", "Safari",
			"com.apple.WebKit.Networking", "firefox", "plugin-container",
		},
	}
}

// Dir returns $XDG_CONFIG_HOME/agentctl or ~/.config/agentctl, or
// %AppData%/agentctl on Windows.
func Dir() (string, error) {
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		return filepath.Join(x, "agentctl"), nil
	}
	if runtime.GOOS == "windows" {
		d, err := os.UserConfigDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(d, "agentctl"), nil
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(h, ".config", "agentctl"), nil
}

// Load reads path (if it exists) over the defaults.
func Load(path string) (Config, error) {
	c := Defaults()
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	if c.Interval.Duration < 500*time.Millisecond {
		return c, fmt.Errorf("%s: interval must be >= 500ms", path)
	}
	if c.ExitedRetention.Duration < 0 || c.ReportTimeout.Duration <= 0 {
		return c, fmt.Errorf("%s: exited_retention must be >= 0 and report_timeout > 0", path)
	}
	if c.OpenShell != nil {
		if err := c.OpenShell.validate(c.Interval.Duration); err != nil {
			return c, fmt.Errorf("%s: %w", path, err)
		}
	}
	return c, nil
}

// LoadOrCreateToken returns the API token stored at path, creating a random
// 256-bit token (mode 0600) if absent. A token file readable by group or
// others is rejected rather than silently trusted.
func LoadOrCreateToken(path string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	fi, err := os.Stat(path)
	switch {
	case err == nil:
		// Windows has no Unix modes (files report 0666); access there is governed
		// by the ACLs of the user profile directory the token lives in.
		if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
			return "", fmt.Errorf("%s has mode %o; run: chmod 600 %s", path, fi.Mode().Perm(), path)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		tok := strings.TrimSpace(string(b))
		if len(tok) < 32 {
			return "", fmt.Errorf("%s: token too short", path)
		}
		return tok, nil
	case errors.Is(err, fs.ErrNotExist):
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		tok := hex.EncodeToString(buf)
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return "", err
		}
		if _, err := f.WriteString(tok + "\n"); err != nil {
			_ = f.Close()
			return "", err
		}
		return tok, f.Close()
	default:
		return "", err
	}
}
