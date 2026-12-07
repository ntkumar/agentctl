package sysproc

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ntkumar/agentctl/internal/netwatch"
	"github.com/ntkumar/agentctl/internal/procfs"
)

// Fixtures are reconstructed from the documented macOS formats. The darwin-only
// test below runs the real tools through the same parsers and is what proves
// these shapes are right.
const psFixture = `    1     0     0 Ss    10432   0:21.42 Mon Nov  3 08:12:44 2025 ??       /sbin/launchd
  812   501   501 S+    55120   1:02.33 Sat Dec  6 18:02:11 2026 ttys003  claude --resume 0f8e2b5c-1111-4222-8333-944455556666
  900   501   501 S    201344  12:34.56 Sat Dec  6 18:05:00 2026 ??       /Applications/Visual Studio Code.app/Contents/MacOS/Electron --type=utility --foo bar
  901   501   501 T       800   0:00.00 Sat Dec  6 18:05:01 2026 ttys004  node /usr/local/lib/node_modules/@anthropic-ai/claude-code/cli.js
  902   501   501 Z         0   0:00.01 Sat Dec  6 18:05:02 2026 ??       (sh)
  903   501   501 R    10000 1-02:03:04 Sat Dec 26 09:05:02 2026 ttys005  python3 -m uvicorn app:app
garbage line
`

const commFixture = `    1 /sbin/launchd
  812 /Users/dev/.local/share/claude/versions/2.1.337
  900 /Applications/Visual Studio Code.app/Contents/MacOS/Electron
  901 /usr/local/bin/node
  903 /usr/bin/python3
`

func TestParseScan(t *testing.T) {
	procs := parseScan([]byte(psFixture), parseComms([]byte(commFixture)))
	if len(procs) != 6 {
		t.Fatalf("parsed %d processes, want 6: %v", len(procs), procs)
	}

	p := procs[812]
	if p.PPID != 501 || p.UID != 501 || p.State != 'S' || p.RSSBytes != 55120*1024 || p.TTY != "/dev/ttys003" {
		t.Errorf("fields: %+v", p)
	}
	if p.UTime != 6233 { // 1:02.33 -> 62.33s
		t.Errorf("cpu centiseconds = %d, want 6233", p.UTime)
	}
	want := time.Date(2026, 12, 6, 18, 2, 11, 0, time.Local)
	if got := time.Unix(int64(p.StartTicks/procfs.ClockTicks), 0); !got.Equal(want) {
		t.Errorf("start = %v, want %v", got, want)
	}
	// Executable differs from argv[0]: argv is split on whitespace.
	if strings.Join(p.Cmdline, " ") != "claude --resume 0f8e2b5c-1111-4222-8333-944455556666" || p.Comm != "2.1.337" {
		t.Errorf("cmdline=%q comm=%q", p.Cmdline, p.Comm)
	}

	// An executable path containing spaces survives because it equals comm.
	e := procs[900]
	if len(e.Cmdline) != 4 || e.Cmdline[0] != "/Applications/Visual Studio Code.app/Contents/MacOS/Electron" || e.TTY != "" || e.Comm != "Electron" {
		t.Errorf("spaced path: %q tty=%q comm=%q", e.Cmdline, e.TTY, e.Comm)
	}
	if procs[901].State != 'T' || procs[901].Cmdline[0] != "node" {
		t.Errorf("stopped node: %+v", procs[901])
	}
	if z := procs[902]; z.State != 'Z' || len(z.Cmdline) != 0 {
		t.Errorf("zombie must have no cmdline (like Linux): %+v", z)
	}
	if procs[903].UTime != (24*3600+2*3600+3*60+4)*100 { // 1-02:03:04
		t.Errorf("day-form cpu = %d", procs[903].UTime)
	}
	if procs[1].Comm != "launchd" || procs[1].TTY != "" {
		t.Errorf("launchd: %+v", procs[1])
	}
}

func TestParseCPUTime(t *testing.T) {
	for in, want := range map[string]uint64{
		"0:00.00": 0, "0:01.23": 123, "12:34.56": 75456, "1:02:03": 372300, "2-00:00:00": 17280000,
	} {
		if got, err := parseCPUTime(in); err != nil || got != want {
			t.Errorf("parseCPUTime(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "12", "a:b", "-1:00"} {
		if _, err := parseCPUTime(bad); err == nil {
			t.Errorf("parseCPUTime(%q) accepted", bad)
		}
	}
}

func TestParseLstart(t *testing.T) {
	for _, in := range []string{"Sat Dec  6 18:02:11 2026", "Sat Dec 6 18:02:11 2026", " Sat Dec 16 18:02:11 2026\n"} {
		if _, err := parseLstart(in); err != nil {
			t.Errorf("parseLstart(%q): %v", in, err)
		}
	}
	if _, err := parseLstart(""); err == nil {
		t.Error("empty lstart accepted")
	}
}

func TestParseLsof(t *testing.T) {
	out := "p812\nfcwd\nn/Users/dev/proj\nftxt\nn/Users/dev/.local/bin/claude\nf0\nn/dev/ttys003\nf3\nn/private/tmp/claude-501/-Users-dev-proj/0f8e2b5c-1111-4222-8333-944455556666/tasks\nf7\nn/Users/dev/.claude/projects/-Users-dev-proj/0f8e2b5c-1111-4222-8333-944455556666.jsonl\np900\nfcwd\nn/\n"
	files := parseLsof([]byte(out))
	if len(files) != 6 {
		t.Fatalf("got %d records: %+v", len(files), files)
	}
	if files[0] != (lsofFile{pid: 812, fd: "cwd", name: "/Users/dev/proj"}) || files[5].pid != 900 {
		t.Errorf("records: %+v", files)
	}

	// -Fpn without f still yields records.
	if got := parseLsof([]byte("p5\nn1.2.3.4:1->5.6.7.8:443\n")); len(got) != 1 || got[0].pid != 5 || got[0].name == "" {
		t.Errorf("no-f form: %+v", got)
	}
}

func TestParseConnName(t *testing.T) {
	l, r, ok := parseConnName("192.168.1.5:50123->160.79.104.10:443")
	if !ok || l.Port() != 50123 || r != netip.MustParseAddrPort("160.79.104.10:443") {
		t.Errorf("v4: %v %v %v", l, r, ok)
	}
	_, r, ok = parseConnName("[2001:db8::1]:50123->[2607:f8b0:4005::5]:443")
	if !ok || r.Port() != 443 || !r.Addr().Is6() {
		t.Errorf("v6: %v %v", r, ok)
	}
	_, r, ok = parseConnName("[::ffff:1.2.3.4]:5->[::ffff:5.6.7.8]:443")
	if !ok || !r.Addr().Is4() {
		t.Errorf("v4-mapped must be unmapped: %v %v", r, ok)
	}
	for _, bad := range []string{"*:443", "127.0.0.1:80", "a->b", "", "1.2.3.4:1->"} {
		if _, _, ok := parseConnName(bad); ok {
			t.Errorf("accepted %q", bad)
		}
	}
}

// fakeRunner replays canned output keyed by command and records the calls.
type fakeRunner struct {
	out   map[string]string
	calls []string
}

func (f *fakeRunner) run(_ context.Context, name string, args ...string) ([]byte, error) {
	key := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, key)
	for prefix, out := range f.out {
		if strings.HasPrefix(key, prefix) {
			return []byte(out), nil
		}
	}
	return nil, nil
}

func TestPSSourceWithFakeTools(t *testing.T) {
	fr := &fakeRunner{out: map[string]string{
		"ps -axww -o pid=,ppid=":   psFixture,
		"ps -axww -o pid=,comm=":   commFixture,
		"ps -o lstart= -p 812":     "Sat Dec  6 18:02:11 2026\n",
		"lsof -w -a -d cwd -Fn -p": "p812\nfcwd\nn/Users/dev/proj\n",
		"lsof -w -Fn -p 812":       "p812\nf0\nn/dev/ttys003\nfcwd\nn/Users/dev/proj\nf9\nn/x/y.jsonl\n",
		"lsof -nP -w -iTCP":        "p812\nf14\nn192.168.1.5:50123->160.79.104.10:443\nf15\nn127.0.0.1:50124->127.0.0.1:11434\nf16\nn192.168.1.5:50125->93.184.216.34:443\np900\nf3\nn10.0.0.1:1->160.79.104.10:443\np4242\nf3\nn10.0.0.1:2->160.79.104.10:443\n",
	}}
	ps := newPS(fr.run)

	if bt, _ := ps.BootTime(); !bt.Equal(time.Unix(0, 0)) {
		t.Errorf("boot time = %v", bt)
	}
	procs, err := ps.Scan()
	if err != nil || len(procs) != 6 {
		t.Fatalf("scan: %d procs, %v", len(procs), err)
	}
	st, err := ps.StartTicks(812)
	if err != nil || st != procs[812].StartTicks {
		t.Errorf("StartTicks = %d, %v; want %d (must agree with Scan or signalling rejects every process)", st, err, procs[812].StartTicks)
	}
	if got := ps.Cwd(812); got != "/Users/dev/proj" {
		t.Errorf("cwd = %q", got)
	}
	files := ps.OpenFiles(812)
	if len(files) != 1 || files[0] != "/x/y.jsonl" { // fds 0-2 and cwd are excluded
		t.Errorf("open files = %v", files)
	}
	ps.OpenFiles(812)
	n := 0
	for _, c := range fr.calls {
		if strings.HasPrefix(c, "lsof -w -Fn -p 812") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("OpenFiles ran lsof %d times for two calls; the cache should absorb the second", n)
	}
	if ps.Environ(812) != nil {
		t.Error("Environ must report unavailable")
	}

	w := netwatch.New("", []netwatch.Endpoint{{Host: "api.anthropic.com"}}, map[int]string{11434: "ollama"})
	w.SetResolvedForTest(map[netip.Addr]netwatch.Endpoint{netip.MustParseAddr("160.79.104.10"): {Host: "api.anthropic.com"}})
	conns, err := ps.LLMConns(w, procs, func(*procfs.Proc) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	if len(conns[812]) != 2 {
		t.Errorf("pid 812 conns: %+v", conns[812])
	}
	hosts := map[string]bool{}
	for _, c := range conns[812] {
		hosts[c.Host] = true
	}
	if !hosts["api.anthropic.com"] || !hosts["ollama"] {
		t.Errorf("hosts: %v", hosts)
	}
	if len(conns[900]) != 1 {
		t.Errorf("pid 900: %+v", conns[900])
	}
	if _, ok := conns[4242]; ok {
		t.Error("a pid absent from the process table must be ignored")
	}
	if inspectNone, _ := ps.LLMConns(w, procs, func(*procfs.Proc) bool { return false }); len(inspectNone) != 0 {
		t.Error("uninspectable processes must be skipped")
	}
}

// Runs the real ps and lsof of the machine through the parsers. Only meaningful
// on macOS, where it is the check that the reconstructed formats are right.
func TestPSAgainstRealTools(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS only")
	}
	ps := NewPS()
	procs, err := ps.Scan()
	if err != nil {
		t.Fatal(err)
	}
	me := procs[os.Getpid()]
	if me == nil {
		t.Fatalf("own pid %d missing from a scan of %d processes", os.Getpid(), len(procs))
	}
	if me.PPID != os.Getppid() || me.UID != uint32(os.Getuid()) || me.State == 0 || me.RSSBytes == 0 {
		t.Errorf("own process fields: %+v", me)
	}
	exe, _ := os.Executable()
	if len(me.Cmdline) == 0 || filepath.Base(me.Cmdline[0]) != filepath.Base(exe) {
		t.Errorf("cmdline %q does not start with %q", me.Cmdline, exe)
	}
	if age := time.Since(time.Unix(int64(me.StartTicks/procfs.ClockTicks), 0)); age < 0 || age > time.Hour {
		t.Errorf("implausible start time (age %v)", age)
	}
	if st, err := ps.StartTicks(os.Getpid()); err != nil || st != me.StartTicks {
		t.Errorf("StartTicks=%d,%v Scan=%d: signalling would refuse to act", st, err, me.StartTicks)
	}

	wd, _ := os.Getwd()
	want, _ := filepath.EvalSymlinks(wd)
	if got := ps.Cwd(os.Getpid()); got != want {
		t.Errorf("Cwd = %q, want %q", got, want)
	}

	f, err := os.Create(filepath.Join(t.TempDir(), "held-open.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	found := false
	for _, n := range ps.OpenFiles(os.Getpid()) {
		found = found || strings.HasSuffix(n, "held-open.jsonl")
	}
	if !found {
		t.Errorf("open file not reported: %v", ps.OpenFiles(os.Getpid()))
	}
}
