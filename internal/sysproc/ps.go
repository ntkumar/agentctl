package sysproc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ntkumar/agentctl/internal/netwatch"
	"github.com/ntkumar/agentctl/internal/procfs"
)

// PS implements Source with the ps(1) and lsof(8) that ship with macOS, so the
// binary stays pure Go (no cgo, one cross-compile for every target).
//
// Everything here is parsing of tool output, kept in plain functions that the
// tests feed with fixtures. The parsers are OS-independent; only the choice of
// flags is macOS-specific. Known limits, all consequences of using ps:
//   - argv is reconstructed from the joined args string, so an executable path
//     containing spaces is only handled when it matches `comm` exactly, and
//     arguments containing spaces are split.
//   - Environ is not available, so tmux focus and the CLAUDE_CONFIG_DIR /
//     CODEX_HOME overrides are unsupported (the defaults under $HOME are used).
//   - Start identity has one-second resolution.
type PS struct {
	run     Runner
	timeout time.Duration

	mu    sync.Mutex
	files map[int]fileCache
}

// Runner executes a command and returns its stdout. A non-zero exit that still
// produced output is not an error (lsof exits 1 when some items are missing).
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

type fileCache struct {
	at    time.Time
	files []string
}

// openFilesTTL bounds how often lsof runs per agent; the file a session holds
// open does not change second to second.
const openFilesTTL = 10 * time.Second

// NewPS returns a Source that shells out to ps and lsof.
func NewPS() *PS { return newPS(execRunner) }

func newPS(run Runner) *PS {
	return &PS{run: run, timeout: 3 * time.Second, files: map[int]fileCache{}}
}

func execRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C", "LANG=C") // stable lstart/time formats
	out, err := cmd.Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(out) > 0 {
		return out, nil
	}
	return out, err
}

func (p *PS) exec(name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), p.timeout)
	defer cancel()
	return p.run(ctx, name, args...)
}

// BootTime is the Unix epoch: StartTicks is unix-seconds*100, so the monitor's
// "boot time + ticks/100" arithmetic yields the real start time unchanged.
func (p *PS) BootTime() (time.Time, error) { return time.Unix(0, 0), nil }

const psColumns = "pid=,ppid=,uid=,state=,rss=,time=,lstart=,tty=,args="

// Scan lists every process with two ps calls (the second supplies `comm`, which
// may contain spaces and so cannot share a line with args).
func (p *PS) Scan() (map[int]*procfs.Proc, error) {
	out, err := p.exec("ps", "-axww", "-o", psColumns)
	if err != nil {
		return nil, fmt.Errorf("ps: %w", err)
	}
	var comms map[int]string
	if cout, err := p.exec("ps", "-axww", "-o", "pid=,comm="); err == nil {
		comms = parseComms(cout)
	}
	return parseScan(out, comms), nil
}

func (p *PS) StartTicks(pid int) (uint64, error) {
	out, err := p.exec("ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
	if err != nil {
		return 0, err
	}
	t, err := parseLstart(string(out))
	if err != nil {
		return 0, fmt.Errorf("pid %d: %w", pid, err)
	}
	return startTicksOf(t), nil
}

func (p *PS) Cwd(pid int) string {
	out, _ := p.exec("lsof", "-w", "-a", "-d", "cwd", "-Fn", "-p", strconv.Itoa(pid))
	for _, f := range parseLsof(out) {
		if f.fd == "cwd" && f.name != "" {
			return f.name
		}
	}
	return ""
}

func (p *PS) OpenFiles(pid int) []string {
	p.mu.Lock()
	if c, ok := p.files[pid]; ok && time.Since(c.at) < openFilesTTL {
		p.mu.Unlock()
		return c.files
	}
	p.mu.Unlock()

	out, _ := p.exec("lsof", "-w", "-Fn", "-p", strconv.Itoa(pid))
	var files []string
	for _, f := range parseLsof(out) {
		if n, err := strconv.Atoi(f.fd); err == nil && n > 2 && f.name != "" {
			files = append(files, f.name)
		}
	}

	p.mu.Lock()
	for id, c := range p.files { // drop entries for long-gone processes
		if time.Since(c.at) > 5*time.Minute {
			delete(p.files, id)
		}
	}
	p.files[pid] = fileCache{at: time.Now(), files: files}
	p.mu.Unlock()
	return files
}

// Environ is unsupported on macOS (see the type comment).
func (p *PS) Environ(int) map[string]string { return nil }

// Cgroup is empty: macOS has no cgroups.
func (p *PS) Cgroup(int) string { return "" }

// LLMConns asks lsof for every established TCP socket once, then keeps the ones
// w recognises.
func (p *PS) LLMConns(w *netwatch.Watcher, procs map[int]*procfs.Proc, inspectable func(*procfs.Proc) bool) (map[int][]netwatch.Conn, error) {
	out, err := p.exec("lsof", "-nP", "-w", "-iTCP", "-sTCP:ESTABLISHED", "-Fpfn")
	if err != nil && len(out) == 0 {
		return nil, fmt.Errorf("lsof: %w", err)
	}
	res := map[int][]netwatch.Conn{}
	for _, f := range parseLsof(out) {
		proc := procs[f.pid]
		if proc == nil || !inspectable(proc) {
			continue
		}
		local, remote, ok := parseConnName(f.name)
		if !ok {
			continue
		}
		if c, ok := w.Match(local, remote); ok {
			res[f.pid] = append(res[f.pid], c)
		}
	}
	return res, nil
}

// ---- parsers (OS-independent, exercised by fixtures) ------------------------

func startTicksOf(t time.Time) uint64 { return uint64(t.Unix()) * procfs.ClockTicks }

// parseLstart reads ps's lstart ("Sat Dec  6 18:02:11 2026", C locale).
func parseLstart(s string) (time.Time, error) {
	s = strings.Join(strings.Fields(s), " ")
	t, err := time.ParseInLocation("Mon Jan _2 15:04:05 2006", s, time.Local)
	if err != nil {
		return time.Time{}, fmt.Errorf("bad lstart %q: %w", s, err)
	}
	return t, nil
}

// parseCPUTime converts ps's cumulative CPU time to centiseconds. Accepted
// forms: "0:01.23", "12:34.56", "1:02:03", "1-02:03:04".
func parseCPUTime(s string) (uint64, error) {
	var days float64
	if d, rest, ok := strings.Cut(s, "-"); ok {
		v, err := strconv.ParseFloat(d, 64)
		if err != nil {
			return 0, fmt.Errorf("bad cpu time %q", s)
		}
		days, s = v, rest
	}
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, fmt.Errorf("bad cpu time %q", s)
	}
	secs := 0.0
	for _, part := range parts {
		v, err := strconv.ParseFloat(part, 64)
		if err != nil || v < 0 {
			return 0, fmt.Errorf("bad cpu time %q", s)
		}
		secs = secs*60 + v
	}
	return uint64((secs+days*86400)*procfs.ClockTicks + 0.5), nil
}

// skipFields drops the first n whitespace-separated tokens of s and returns
// them with the untouched remainder (so free text keeps its spacing).
func skipFields(s string, n int) (head []string, rest string) {
	for i := 0; i < n; i++ {
		s = strings.TrimLeft(s, " \t")
		j := strings.IndexAny(s, " \t")
		if j < 0 {
			return append(head, s), ""
		}
		head = append(head, s[:j])
		s = s[j:]
	}
	return head, strings.TrimLeft(s, " \t")
}

// parseScan turns `ps -axww -o pid=,ppid=,uid=,state=,rss=,time=,lstart=,tty=,args=`
// output into processes. comms maps pid -> executable path (may be nil).
func parseScan(out []byte, comms map[int]string) map[int]*procfs.Proc {
	procs := map[int]*procfs.Proc{}
	for _, line := range strings.Split(string(out), "\n") {
		// 12 fixed tokens: pid ppid uid state rss time lstart(5) tty
		f, args := skipFields(line, 12)
		if len(f) < 12 {
			continue
		}
		pid, e1 := strconv.Atoi(f[0])
		ppid, e2 := strconv.Atoi(f[1])
		uid, e3 := strconv.ParseUint(f[2], 10, 32)
		rssKB, e4 := strconv.ParseUint(f[4], 10, 64)
		cpu, e5 := parseCPUTime(f[5])
		start, e6 := parseLstart(strings.Join(f[6:11], " "))
		if pid <= 0 || e1 != nil || e2 != nil || e3 != nil || e4 != nil || e5 != nil || e6 != nil {
			continue
		}
		pr := &procfs.Proc{
			PID: pid, PPID: ppid, UID: uint32(uid), State: f[3][0],
			RSSBytes: rssKB * 1024, UTime: cpu, StartTicks: startTicksOf(start), Threads: 1,
		}
		if tty := f[11]; tty != "??" && tty != "?" && tty != "-" {
			pr.TTY = "/dev/" + tty
		}
		comm := comms[pid]
		if pr.State != 'Z' { // a zombie has no command line, like on Linux
			pr.Cmdline = splitArgs(args, comm)
		}
		pr.Exe = comm
		if comm != "" {
			pr.Comm = filepath.Base(comm)
		} else if len(pr.Cmdline) > 0 {
			pr.Comm = filepath.Base(pr.Cmdline[0])
		}
		procs[pid] = pr
	}
	return procs
}

// parseComms reads `ps -axww -o pid=,comm=`.
func parseComms(out []byte) map[int]string {
	m := map[int]string{}
	for _, line := range strings.Split(string(out), "\n") {
		f, rest := skipFields(line, 1)
		if pid, err := strconv.Atoi(f[0]); err == nil && rest != "" {
			m[pid] = rest
		}
	}
	return m
}

// splitArgs recovers argv from ps's joined args. When the line starts with the
// process's full executable path (which may contain spaces) that path is argv[0]
// and only the remainder is split on whitespace.
func splitArgs(args, comm string) []string {
	args = strings.TrimSpace(args)
	if args == "" {
		return nil
	}
	if comm != "" && strings.HasPrefix(args, comm) && (len(args) == len(comm) || args[len(comm)] == ' ') {
		return append([]string{comm}, strings.Fields(args[len(comm):])...)
	}
	return strings.Fields(args)
}

type lsofFile struct {
	pid  int
	fd   string // "cwd", "txt", "3", ...
	name string
}

// parseLsof reads lsof's -F output: one field per line, tagged by its first
// character. 'p' starts a process, 'f' starts a file, 'n' names the current
// file. A name with no preceding 'f' (when -Ff was not requested) still yields
// a record.
func parseLsof(out []byte) []lsofFile {
	var files []lsofFile
	pid := 0
	open := false // the last record has not been given a name yet
	for _, line := range bytes.Split(out, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		val := string(line[1:])
		switch line[0] {
		case 'p':
			pid, _ = strconv.Atoi(val)
			open = false
		case 'f':
			files = append(files, lsofFile{pid: pid, fd: val})
			open = true
		case 'n':
			if open {
				files[len(files)-1].name = val
				open = false
			} else {
				files = append(files, lsofFile{pid: pid, name: val})
			}
		}
	}
	return files
}

// parseConnName parses lsof's "local->remote" socket name, IPv4 or "[v6]:port".
func parseConnName(name string) (local, remote netip.AddrPort, ok bool) {
	l, r, found := strings.Cut(name, "->")
	if !found {
		return local, remote, false
	}
	var err1, err2 error
	local, err1 = netip.ParseAddrPort(l)
	remote, err2 = netip.ParseAddrPort(strings.TrimSpace(strings.SplitN(r, " ", 2)[0]))
	if err1 != nil || err2 != nil {
		return local, remote, false
	}
	return netip.AddrPortFrom(local.Addr().Unmap(), local.Port()), netip.AddrPortFrom(remote.Addr().Unmap(), remote.Port()), true
}
