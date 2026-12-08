package monitor

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ntkumar/agentctl/internal/openshell"
	"github.com/ntkumar/agentctl/internal/procfs"
	"github.com/ntkumar/agentctl/internal/sysproc"
)

type linkSource struct {
	unitSource
	procs  map[int]*procfs.Proc
	mounts map[int]string // pid -> channel volume
	reads  map[int]int
}

func (s *linkSource) Scan() (map[int]*procfs.Proc, error) { return s.procs, nil }
func (s *linkSource) MountInfo(pid int) ([]byte, error) {
	s.reads[pid]++
	return []byte("1 2 3:4 /var/lib/docker/volumes/" + s.mounts[pid] + "/_data /.openshell/channel rw - ext4 /dev/x rw\n"), nil
}

func TestAgentsLinkedToSandbox(t *testing.T) {
	const (
		scope = "/system.slice/docker-" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" + ".scope"
		shim  = "/system.slice/containerd.service"
		first = 900010 // the container's first process
		agent = 900011 // its child, an agent
		execd = 900012 // an agent added by an exec: parent outside, younger
		plain = 900013 // an agent outside any container
	)
	uid := uint32(os.Getuid())
	proc := func(pid, ppid int, start uint64, name string) *procfs.Proc {
		return &procfs.Proc{PID: pid, PPID: ppid, StartTicks: start, UID: uid, State: 'S', Cmdline: []string{name}}
	}
	alpha := openshell.ChannelVolume("ns", "id-alpha")
	beta := openshell.ChannelVolume("ns", "id-beta")
	src := &linkSource{
		unitSource: unitSource{Unsupported: &sysproc.Unsupported{}, cgroups: map[int]string{
			900001: shim, first: scope, agent: scope, execd: scope, plain: "/user.slice/session-1.scope",
		}},
		procs: map[int]*procfs.Proc{
			900001: proc(900001, 1, 5, "shim"),
			first:  proc(first, 900001, 10, "openshell-sandbox"),
			agent:  proc(agent, first, 20, "unit-fake-agent"),
			execd:  proc(execd, 900001, 30, "unit-fake-agent"),
			plain:  proc(plain, 1, 40, "unit-fake-agent"),
		},
		// The agents' own mounts name another sandbox, and must not be believed.
		mounts: map[int]string{first: alpha, agent: beta, execd: beta, plain: beta},
		reads:  map[int]int{},
	}
	root := t.TempDir()
	putCgroup(t, root, scope, "cgroup.procs", "900012\n900011\n900010\n")
	m, hub := newUnitMonitor(t, unitSource{Unsupported: &sysproc.Unsupported{}}, root)
	m.sys = src
	list := &fakeSandboxes{list: []openshell.Sandbox{{ID: "id-alpha", Name: "alpha"}, {ID: "id-beta", Name: "beta"}}}
	m.o.Sandboxes, m.o.SandboxNamespace = list, "ns"

	expect := func(step, want string) {
		t.Helper()
		m.Tick(time.Now())
		for _, pid := range []int{agent, execd, plain} {
			a := find(hub.Latest(), func(a Agent) bool { return a.PID == pid && a.ExitedAt == nil })
			if a == nil {
				t.Fatalf("%s: no agent %d", step, pid)
			}
			w := want
			if pid == plain {
				w = ""
			}
			if a.Sandbox != w || (w != "") != strings.HasPrefix(a.SandboxID, "id-") {
				t.Errorf("%s: pid %d in %q (%q), want %q", step, pid, a.Sandbox, a.SandboxID, w)
			}
		}
	}

	expect("not listed yet", "")
	if len(src.reads) != 0 {
		t.Fatalf("mounts read with no sandboxes: %v", src.reads)
	}
	m.pollSandboxes(context.Background())
	expect("listed", "alpha")
	expect("again", "alpha")
	if src.reads[first] != 1 || len(src.reads) != 1 {
		t.Errorf("want one read, of the first process: %v", src.reads)
	}

	src.procs[first] = proc(first, 900001, 11, "openshell-sandbox") // restarted
	src.mounts[first] = beta
	expect("new first process", "beta")

	src.mounts[first] = openshell.ChannelVolume("another", "id-beta")
	src.procs[first] = proc(first, 900001, 12, "openshell-sandbox")
	expect("unknown volume", "")

	src.mounts[first] = alpha
	src.procs[first] = proc(first, 900001, 13, "openshell-sandbox")
	// Two processes as old as each other, both with an outside parent: no answer.
	src.procs[first] = proc(first, 900001, 14, "openshell-sandbox")
	src.procs[execd] = proc(execd, 900001, 14, "unit-fake-agent")
	expect("tie", "")
	src.procs[execd] = proc(execd, 900001, 31, "unit-fake-agent") // a start time not used before
	src.procs[first] = proc(first, 900001, 15, "openshell-sandbox")
	expect("tie gone", "alpha")

	list.list = nil
	m.pollSandboxes(context.Background())
	expect("none listed", "")
}
