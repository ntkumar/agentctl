// Package procfs reads the subset of Linux /proc that agentctl needs.
//
// Every reader takes an explicit root (normally "/proc") so tests can point it
// at a fixture tree. Readers never fail a whole scan because one process
// vanished or is unreadable: processes routinely exit between readdir and
// open, and processes owned by other users hide most of their files.
package procfs

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ClockTicks is USER_HZ. The kernel fixes it at 100 on every mainstream Linux
// ABI (x86, arm64, riscv, ppc), independently of CONFIG_HZ, and Go's stdlib
// has no sysconf(_SC_CLK_TCK) to ask.
const ClockTicks = 100

// Proc is a point-in-time view of one process.
type Proc struct {
	PID        int
	PPID       int
	PGID       int
	SID        int
	Comm       string
	State      byte   // R, S, D, T, t, Z, I ...
	TTYNr      int    // raw tty_nr (Linux only)
	TTY        string // device path such as /dev/pts/3, empty if none
	UTime      uint64 // ticks
	STime      uint64 // ticks
	StartTicks uint64 // ticks since boot; with PID, a stable process identity
	Threads    int
	RSSBytes   uint64
	UID        uint32
	Cmdline    []string
	Exe        string // empty if unreadable
	Cwd        string // empty if unreadable
}

// CPUTicks is user+system time consumed so far.
func (p *Proc) CPUTicks() uint64 { return p.UTime + p.STime }

// Key identifies a process across PID reuse.
func (p *Proc) Key() string { return fmt.Sprintf("%d:%d", p.PID, p.StartTicks) }

var pageSize = uint64(os.Getpagesize())

// Scan reads every numeric entry under root. Processes that disappear or
// cannot be read mid-scan are skipped.
func Scan(root string) (map[int]*Proc, error) {
	ents, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	out := make(map[int]*Proc, len(ents))
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		p, err := Read(root, pid)
		if err != nil {
			continue
		}
		out[pid] = p
	}
	return out, nil
}

// Read loads a single process. Only /proc/<pid>/stat is mandatory; the other
// files are best-effort.
func Read(root string, pid int) (*Proc, error) {
	dir := filepath.Join(root, strconv.Itoa(pid))
	statB, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return nil, err
	}
	p, err := ParseStat(statB)
	if err != nil {
		return nil, fmt.Errorf("pid %d: %w", pid, err)
	}
	p.UID = dirOwner(dir)
	if b, err := os.ReadFile(filepath.Join(dir, "statm")); err == nil {
		if f := strings.Fields(string(b)); len(f) >= 2 {
			if pages, err := strconv.ParseUint(f[1], 10, 64); err == nil {
				p.RSSBytes = pages * pageSize
			}
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "cmdline")); err == nil {
		p.Cmdline = splitNul(b)
	}
	p.TTY = TTYName(p.TTYNr)
	p.Exe, _ = os.Readlink(filepath.Join(dir, "exe"))
	p.Cwd, _ = os.Readlink(filepath.Join(dir, "cwd"))
	return p, nil
}

// StartTicksOf re-reads only the start time; used to guard against PID reuse
// immediately before acting on a process.
func StartTicksOf(root string, pid int) (uint64, error) {
	b, err := os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, err
	}
	p, err := ParseStat(b)
	if err != nil {
		return 0, err
	}
	return p.StartTicks, nil
}

// ParseStat parses /proc/<pid>/stat. comm may contain spaces and ')' so the
// split point is the LAST ')' in the buffer.
func ParseStat(b []byte) (*Proc, error) {
	lp := bytes.IndexByte(b, '(')
	rp := bytes.LastIndexByte(b, ')')
	if lp < 0 || rp < lp {
		return nil, errors.New("malformed stat: no comm")
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b[:lp])))
	if err != nil {
		return nil, fmt.Errorf("malformed stat pid: %w", err)
	}
	f := strings.Fields(string(b[rp+1:]))
	// f[0] is field 3 (state); field N is f[N-3]. We need up to field 22.
	if len(f) < 20 {
		return nil, fmt.Errorf("malformed stat: %d fields", len(f))
	}
	p := &Proc{PID: pid, Comm: string(b[lp+1 : rp])}
	if len(f[0]) > 0 {
		p.State = f[0][0]
	}
	ints := []struct {
		idx int
		dst *int
	}{{1, &p.PPID}, {2, &p.PGID}, {3, &p.SID}, {4, &p.TTYNr}, {17, &p.Threads}}
	for _, x := range ints {
		v, err := strconv.Atoi(f[x.idx])
		if err != nil {
			return nil, fmt.Errorf("stat field %d: %w", x.idx+3, err)
		}
		*x.dst = v
	}
	u64s := []struct {
		idx int
		dst *uint64
	}{{11, &p.UTime}, {12, &p.STime}, {19, &p.StartTicks}}
	for _, x := range u64s {
		v, err := strconv.ParseUint(f[x.idx], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("stat field %d: %w", x.idx+3, err)
		}
		*x.dst = v
	}
	return p, nil
}

// BootTime reads btime from <root>/stat.
func BootTime(root string) (time.Time, error) {
	b, err := os.ReadFile(filepath.Join(root, "stat"))
	if err != nil {
		return time.Time{}, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(line, "btime "); ok {
			sec, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 64)
			if err != nil {
				return time.Time{}, err
			}
			return time.Unix(sec, 0), nil
		}
	}
	return time.Time{}, errors.New("btime not found")
}

// Environ returns the process environment. Readable only for processes of the
// same user (or with CAP_SYS_PTRACE). Returns nil on error.
func Environ(root string, pid int) map[string]string {
	b, err := os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "environ"))
	if err != nil {
		return nil
	}
	env := make(map[string]string)
	for _, kv := range splitNul(b) {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	return env
}

// FD is one open file descriptor.
type FD struct {
	Num    int
	Target string
}

// FDTargets returns readlink() of every open fd. Unreadable fds are skipped.
func FDTargets(root string, pid int) []FD {
	dir := filepath.Join(root, strconv.Itoa(pid), "fd")
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := make([]FD, 0, len(ents))
	for _, e := range ents {
		n, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if t, err := os.Readlink(filepath.Join(dir, e.Name())); err == nil {
			out = append(out, FD{Num: n, Target: t})
		}
	}
	return out
}

// NonStdTargets drops stdin/stdout/stderr, which are usually inherited from
// the launching shell and say nothing about the process itself.
func NonStdTargets(fds []FD) []string {
	out := make([]string, 0, len(fds))
	for _, f := range fds {
		if f.Num > 2 {
			out = append(out, f.Target)
		}
	}
	return out
}

// SocketInodes extracts inode numbers from fd targets of the form "socket:[N]".
func SocketInodes(fds []FD) []uint64 {
	var out []uint64
	for _, f := range fds {
		s, ok := strings.CutPrefix(f.Target, "socket:[")
		if !ok {
			continue
		}
		s = strings.TrimSuffix(s, "]")
		if n, err := strconv.ParseUint(s, 10, 64); err == nil {
			out = append(out, n)
		}
	}
	return out
}

// TTYName renders tty_nr (dev_t) as a device path. Only pts and tty majors
// are decoded; anything else returns "".
func TTYName(nr int) string {
	if nr == 0 {
		return ""
	}
	major := (nr >> 8) & 0xfff
	minor := (nr & 0xff) | ((nr >> 12) & 0xfff00)
	switch {
	case major >= 136 && major <= 143:
		return fmt.Sprintf("/dev/pts/%d", (major-136)*256+minor)
	case major == 4 && minor < 64:
		return fmt.Sprintf("/dev/tty%d", minor)
	}
	return ""
}

func splitNul(b []byte) []string {
	b = bytes.TrimRight(b, "\x00")
	if len(b) == 0 {
		return nil
	}
	parts := bytes.Split(b, []byte{0})
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = string(p)
	}
	return out
}

// Cgroup returns the process's cgroup v2 path, or "" if it cannot be read or the
// system has no unified hierarchy.
func Cgroup(root string, pid int) string {
	b, err := os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		if path, ok := strings.CutPrefix(line, "0::"); ok {
			return path
		}
	}
	return ""
}
