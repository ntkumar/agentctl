// Package control signals agent process trees and focuses their terminals.
package control

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/ntkumar/agentctl/internal/procfs"
)

// ErrStale means the PID now belongs to a different process.
var ErrStale = errors.New("process identity changed (pid reused or exited)")

// Procs is the slice of the platform layer that signalling needs.
type Procs interface {
	Scan() (map[int]*procfs.Proc, error)
	StartTicks(pid int) (uint64, error)
}

// signalOne signals pid only if it is still the process that started at
// startTicks.
//
// On Linux, since Go 1.23, os.FindProcess holds a pidfd (kernel >= 5.3) and
// Process.Signal uses pidfd_send_signal, so the identity check below cannot
// race with PID reuse: once the pidfd is open, the number cannot be recycled
// to a process the fd does not refer to.
//
// On macOS there is no pidfd: this is check-then-kill(2). The window between
// the check and the signal is microseconds, but it is not zero.
func signalOne(src Procs, pid int, startTicks uint64, sig syscall.Signal) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	defer func() { _ = p.Release() }()
	st, err := src.StartTicks(pid)
	if err != nil || st != startTicks {
		return ErrStale
	}
	if err := p.Signal(sig); err != nil {
		if errors.Is(err, os.ErrProcessDone) {
			return ErrStale
		}
		return err
	}
	return nil
}

// SignalTree signals root (verified against rootStart) and, if tree is set,
// every current descendant. Order matters: for SIGSTOP/SIGTERM/SIGKILL the
// parent goes first so it cannot respawn children mid-walk; for SIGCONT
// (reverse=true) children resume before the parent that waits on them. A
// descendant for which include returns false is left alone, with its subtree.
func SignalTree(src Procs, root int, rootStart uint64, sig syscall.Signal, tree, reverse bool, include func(*procfs.Proc) bool) error {
	type target struct {
		pid   int
		start uint64
	}
	targets := []target{{root, rootStart}}
	if tree {
		procs, err := src.Scan()
		if err != nil {
			return err
		}
		if p := procs[root]; p == nil || p.StartTicks != rootStart {
			return ErrStale
		}
		children := map[int][]int{}
		for pid, p := range procs {
			children[p.PPID] = append(children[p.PPID], pid)
		}
		self := os.Getpid()
		for i := 0; i < len(targets); i++ {
			for _, c := range children[targets[i].pid] {
				if c != self && (include == nil || include(procs[c])) {
					targets = append(targets, target{c, procs[c].StartTicks})
				}
			}
		}
	}
	if reverse {
		for i, j := 0, len(targets)-1; i < j; i, j = i+1, j-1 {
			targets[i], targets[j] = targets[j], targets[i]
		}
	}
	var errs []error
	for _, t := range targets {
		err := signalOne(src, t.pid, t.start, sig)
		switch {
		case err == nil:
		case t.pid == root:
			errs = append(errs, fmt.Errorf("pid %d: %w", t.pid, err))
		case errors.Is(err, ErrStale):
			// a child exiting during the walk is expected
		default:
			errs = append(errs, fmt.Errorf("pid %d: %w", t.pid, err))
		}
	}
	return errors.Join(errs...)
}

// TmuxTarget extracts the tmux socket and pane from an agent's environment.
// TMUX has the form "<socket>,<server-pid>,<session-index>".
func TmuxTarget(env map[string]string) (socket, pane string, ok bool) {
	pane = env["TMUX_PANE"]
	sock, _, _ := strings.Cut(env["TMUX"], ",")
	if sock == "" || !strings.HasPrefix(pane, "%") {
		return "", "", false
	}
	return sock, pane, true
}

// FocusTmux brings the agent's pane to the front in its tmux session.
func FocusTmux(env map[string]string) error {
	sock, pane, ok := TmuxTarget(env)
	if !ok {
		return errors.New("agent is not running inside tmux")
	}
	bin, err := exec.LookPath("tmux")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	run := func(args ...string) error {
		out, err := exec.CommandContext(ctx, bin, append([]string{"-S", sock}, args...)...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("tmux %s: %v: %s", args[0], err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	if err := run("select-window", "-t", pane); err != nil {
		return err
	}
	if err := run("select-pane", "-t", pane); err != nil {
		return err
	}
	_ = run("switch-client", "-t", pane) // fails harmlessly when no client context
	return nil
}
