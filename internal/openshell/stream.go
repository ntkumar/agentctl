package openshell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode"
)

const (
	maxLine = 8 << 10
	backlog = "20" // lines of history asked for on each connection
)

// Logs follows sandbox logs through the openshell CLI.
type Logs struct {
	path string
	env  []string
}

// NewLogs returns a Logs for the CLI at path, with env added to the daemon's
// own environment.
func NewLogs(path string, env map[string]string) *Logs {
	return &Logs{path: path, env: environ(env)}
}

func environ(extra map[string]string) []string {
	out := os.Environ()
	for k, v := range extra {
		out = append(out, k+"="+v) // the last value of a key wins
	}
	return out
}

// Follow calls line for each log line of the named sandbox until the CLI exits
// or ctx is cancelled. Lines longer than 8 KiB are dropped.
func (l *Logs) Follow(ctx context.Context, name string, line func(string)) error {
	// The name is an argument of its own: it must not look like an option.
	if name == "" || strings.HasPrefix(name, "-") || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return fmt.Errorf("openshell logs: unusable sandbox name %q", name)
	}
	cmd := exec.CommandContext(ctx, l.path, "logs", name, "--tail", "--source", "sandbox", "-n", backlog, "--color", "never")
	cmd.Env = l.env
	cmd.WaitDelay = time.Second
	stderr := &capped{max: 4 << 10}
	cmd.Stdout, cmd.Stderr = &lines{emit: line}, stderr
	dieWithParent(cmd)
	err := cmd.Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil {
		return errors.New("openshell logs: stream ended")
	}
	return fmt.Errorf("openshell logs: %w: %s", err, oneLine(stderr.buf.String()))
}

// lines splits what is written to it, skipping lines over maxLine.
type lines struct {
	emit func(string)
	buf  []byte
	skip bool // the current line is too long
}

func (l *lines) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		part, rest, ended := bytes.Cut(p, []byte("\n"))
		p = rest
		if !l.skip && len(l.buf)+len(part) <= maxLine {
			l.buf = append(l.buf, part...)
		} else {
			l.skip = true
		}
		if ended {
			if !l.skip {
				l.emit(string(l.buf))
			}
			l.buf, l.skip = l.buf[:0], false
		}
	}
	return n, nil
}
