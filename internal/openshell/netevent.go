package openshell

import (
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// NetEvent is one network decision from a sandbox's log. The text in it was
// chosen by whatever ran in the sandbox: show it, never act on it.
type NetEvent struct {
	At      time.Time
	Allowed bool
	Binary  string // program name, for a connection
	Method  string // HTTP method, for a request
	Target  string // host, host:port or scheme://host
}

// String is the event as the activity feed shows it.
func (e NetEvent) String() string {
	s := "denied "
	if e.Allowed {
		s = "allowed "
	}
	switch {
	case e.Method != "":
		return s + e.Method + " " + e.Target
	case e.Binary != "":
		return s + e.Binary + " → " + e.Target
	}
	return s + "name lookup " + e.Target
}

// Lines with any other shape are ignored. A process id in a line is one inside
// the sandbox and is dropped.
var (
	logLine    = regexp.MustCompile(`^\[(\d{1,12})\.(\d{3})\] \[sandbox\] \[OCSF \] \[ocsf\] (.*)$`)
	netOpen    = regexp.MustCompile(`^NET:OPEN \[[A-Z]+\] (ALLOWED|DENIED) (.+)\(\d+\) -> (\S+:\d{1,5}) \[(?:policy|reason):.*\]$`)
	netRefuse  = regexp.MustCompile(`^NET:REFUSE \[[A-Z]+\] DENIED (\S+) \[reason:.*\]$`)
	httpAccess = regexp.MustCompile(`^HTTP:[A-Z]+ \[[A-Z]+\] (ALLOWED|DENIED) ([A-Z]{1,16}) (\S+) \[(?:policy|reason):.*\]$`)
)

const (
	maxHost   = 260 // a 253-byte name and a port
	maxBinary = 64
)

// ParseNetEvent reads one line of `openshell logs`.
func ParseNetEvent(line string) (NetEvent, bool) {
	m := logLine.FindStringSubmatch(line)
	if m == nil {
		return NetEvent{}, false
	}
	sec, _ := strconv.ParseInt(m[1], 10, 64)
	ms, _ := strconv.ParseInt(m[2], 10, 64)
	e := NetEvent{At: time.Unix(sec, ms*int64(time.Millisecond))}
	body := m[3]
	switch {
	case netOpen.MatchString(body):
		f := netOpen.FindStringSubmatch(body)
		e.Allowed, e.Binary, e.Target = f[1] == "ALLOWED", clean(path.Base(f[2]), maxBinary), clean(f[3], maxHost)
	case netRefuse.MatchString(body):
		e.Target = clean(netRefuse.FindStringSubmatch(body)[1], maxHost)
	case httpAccess.MatchString(body):
		f := httpAccess.FindStringSubmatch(body)
		// Only the origin: paths, queries and user names can carry secrets.
		u, err := url.Parse(f[3])
		if err != nil || u.Host == "" {
			return NetEvent{}, false
		}
		e.Allowed, e.Method, e.Target = f[1] == "ALLOWED", f[2], clean(u.Scheme+"://"+u.Host, maxHost)
	default:
		return NetEvent{}, false
	}
	return e, e.Target != ""
}

// clean drops control and formatting characters and limits the length.
func clean(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, s)
	if r := []rune(s); len(r) > limit {
		return string(r[:limit]) + "…"
	}
	return s
}
