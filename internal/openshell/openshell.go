// Package openshell lists NVIDIA OpenShell sandboxes through the openshell CLI.
// It only reads: nothing here changes a sandbox.
package openshell

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
)

// Sandbox is the part of a sandbox record agentctl shows. The CLI returns much
// more, including token ids and key fingerprints, which is deliberately not read.
type Sandbox struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Phase     string `json:"phase"`
	ExitCode  *int   `json:"exit_code,omitempty"`
	CreatedAt string `json:"created_at,omitempty"` // as the CLI prints it
	Workspace string `json:"workspace,omitempty"`
}

// Runner runs the CLI with the given arguments and returns its standard output.
type Runner func(ctx context.Context, args ...string) ([]byte, error)

// Client lists sandboxes.
type Client struct{ run Runner }

// New returns a Client that sends every call to run.
func New(run Runner) *Client { return &Client{run: run} }

const (
	maxPages  = 20
	maxOutput = 8 << 20
	maxError  = 200
)

// List returns every sandbox in the CLI's workspace, sorted by name.
func (c *Client) List(ctx context.Context) ([]Sandbox, error) {
	var all []Sandbox
	token := ""
	for range maxPages {
		args := []string{"sandbox", "list", "-o", "json", "--color", "never"}
		if token != "" {
			args = append(args, "--page-token="+token)
		}
		out, err := c.run(ctx, args...)
		if err != nil {
			return nil, fmt.Errorf("openshell sandbox list: %w", err)
		}
		var page struct {
			Sandboxes *[]Sandbox `json:"sandboxes"`
			Next      string     `json:"next_page_token"`
		}
		if err := json.Unmarshal(out, &page); err != nil {
			return nil, fmt.Errorf("openshell sandbox list: unexpected output: %w", err)
		}
		if page.Sandboxes == nil {
			return nil, errors.New("openshell sandbox list: unexpected output: no sandbox list")
		}
		all = append(all, *page.Sandboxes...)
		if token = page.Next; token == "" {
			sort.Slice(all, func(i, j int) bool { return all[i].Name < all[j].Name })
			return all, nil
		}
	}
	return nil, fmt.Errorf("openshell sandbox list: more than %d pages", maxPages)
}

// Command returns a Runner for the CLI at path, with env added to the daemon's
// own environment. No shell is involved.
func Command(path string, env map[string]string) Runner {
	environ := os.Environ()
	for k, v := range env {
		environ = append(environ, k+"="+v) // the last value of a key wins
	}
	return func(ctx context.Context, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, path, args...)
		cmd.Env = slices.Clone(environ)
		cmd.WaitDelay = time.Second // do not wait for children holding the pipes
		stdout, stderr := &capped{max: maxOutput}, &capped{max: 4 << 10}
		cmd.Stdout, cmd.Stderr = stdout, stderr
		err := cmd.Run()
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case err != nil:
			if msg := oneLine(stderr.buf.String()); msg != "" {
				return nil, fmt.Errorf("%w: %s", err, msg)
			}
			return nil, err
		case stdout.over:
			return nil, errors.New("output too large")
		}
		return stdout.buf.Bytes(), nil
	}
}

// capped keeps the first max bytes written to it and discards the rest.
type capped struct {
	buf  bytes.Buffer
	max  int
	over bool
}

func (c *capped) Write(p []byte) (int, error) {
	n := min(len(p), c.max-c.buf.Len())
	c.buf.Write(p[:n])
	c.over = c.over || n < len(p)
	return len(p), nil
}

// oneLine makes CLI error text fit a warning banner.
func oneLine(s string) string {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
	if r := []rune(s); len(r) > maxError {
		return string(r[:maxError]) + "…"
	}
	return s
}
