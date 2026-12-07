package systemd

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// Runner runs systemctl with the given arguments and returns its output.
type Runner func(ctx context.Context, args ...string) ([]byte, error)

// Manager drives the calling user's service manager through systemctl.
type Manager struct{ run Runner }

// NewManager returns a Manager that sends every call to run.
func NewManager(run Runner) *Manager { return &Manager{run: run} }

// UserManager returns a Manager for `systemctl --user`, or nil if there is no
// systemctl to run.
func UserManager() *Manager {
	bin, err := exec.LookPath("systemctl")
	if err != nil {
		return nil
	}
	return NewManager(func(ctx context.Context, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, bin, append([]string{"--user"}, args...)...).CombinedOutput()
	})
}

// call runs "systemctl <args> -- unit"; the "--" keeps a unit name from being
// read as an option.
func (m *Manager) call(ctx context.Context, unit string, args ...string) (string, error) {
	out, err := m.run(ctx, append(args, "--", unit)...)
	s := strings.TrimSpace(string(out))
	if err != nil {
		return "", fmt.Errorf("systemctl %s %s: %w: %s", args[0], unit, err, s)
	}
	return s, nil
}

// MainPID is the unit's main process, or 0 if it has none.
func (m *Manager) MainPID(ctx context.Context, unit string) (int, error) {
	s, err := m.call(ctx, unit, "show", "--property=MainPID", "--value")
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(s)
}

// Freeze suspends every process in the unit.
func (m *Manager) Freeze(ctx context.Context, unit string) error {
	_, err := m.call(ctx, unit, "freeze")
	return err
}

// Thaw resumes a unit that was frozen itself.
func (m *Manager) Thaw(ctx context.Context, unit string) error {
	_, err := m.call(ctx, unit, "thaw")
	return err
}

// Stop queues the unit to stop, without waiting for it. A unit being stopped is
// not restarted, whatever its Restart= says.
func (m *Manager) Stop(ctx context.Context, unit string) error {
	_, err := m.call(ctx, unit, "stop", "--no-block")
	return err
}

// Kill sends SIGKILL to every process in the unit.
func (m *Manager) Kill(ctx context.Context, unit string) error {
	_, err := m.call(ctx, unit, "kill", "--signal=SIGKILL")
	return err
}
