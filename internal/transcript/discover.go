package transcript

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// How a transcript was tied to a process, from strongest to weakest.
const (
	MatchFD        = "open-fd"   // the process holds the file (or its session dir) open
	MatchArgv      = "argv"      // --resume/--session-id on the command line
	MatchHeuristic = "heuristic" // newest file for the same cwd
)

const uuidRe = `[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`

var (
	// Claude Code keeps /tmp/claude-<uid>/<encoded-cwd>/<session-id>/tasks open.
	claudeFDSession = regexp.MustCompile(`/claude-\d+/[^/]+/(` + uuidRe + `)(/|$)`)
	claudeFDJSONL   = regexp.MustCompile(`/projects/[^/]+/(` + uuidRe + `)\.jsonl$`)
	uuidOnly        = regexp.MustCompile(`^` + uuidRe + `$`)
	nonAlnum        = regexp.MustCompile(`[^a-zA-Z0-9]`)
	codexRollout    = regexp.MustCompile(`/sessions/\d{4}/\d{2}/\d{2}/rollout-[^/]+\.jsonl$`)
)

// ClaudeConfigDir returns $CLAUDE_CONFIG_DIR from the agent's env or ~/.claude.
func ClaudeConfigDir(env map[string]string, home string) string {
	if d := env["CLAUDE_CONFIG_DIR"]; d != "" {
		return d
	}
	return filepath.Join(home, ".claude")
}

// ClaudeProjectDirs returns candidate project dirs for cwd. Current Claude
// Code replaces every non-alphanumeric byte with '-'; older builds replaced
// only '/' (and '.'), so both are tried.
func ClaudeProjectDirs(configDir, cwd string) []string {
	a := nonAlnum.ReplaceAllString(cwd, "-")
	b := strings.NewReplacer("/", "-", ".", "-").Replace(cwd)
	dirs := []string{filepath.Join(configDir, "projects", a)}
	if b != a {
		dirs = append(dirs, filepath.Join(configDir, "projects", b))
	}
	return dirs
}

// ClaudeSessionFromFDs finds the session id from open file descriptors.
func ClaudeSessionFromFDs(targets []string) string {
	for _, t := range targets {
		if m := claudeFDJSONL.FindStringSubmatch(t); m != nil {
			return m[1]
		}
	}
	for _, t := range targets {
		if m := claudeFDSession.FindStringSubmatch(t); m != nil {
			return m[1]
		}
	}
	return ""
}

// ClaudeSessionFromArgs extracts the session id argv states explicitly.
// --session-id names the session itself. --resume does too, unless the session
// is being forked, when it names the one forked from.
func ClaudeSessionFromArgs(argv []string) string {
	value := func(flags ...string) string {
		for i, a := range argv {
			for _, flag := range flags {
				if a == flag && i+1 < len(argv) && uuidOnly.MatchString(argv[i+1]) {
					return argv[i+1]
				}
				if v, ok := strings.CutPrefix(a, flag+"="); ok && uuidOnly.MatchString(v) {
					return v
				}
			}
		}
		return ""
	}
	if id := value("--session-id"); id != "" || slices.Contains(argv, "--fork-session") {
		return id
	}
	return value("--resume", "-r")
}

// FileInfo is a candidate transcript.
type FileInfo struct {
	Path    string
	ModTime time.Time
}

// ClaudeTranscript returns the path for a known session id, or "".
func ClaudeTranscript(configDir, cwd, sessionID string) string {
	for _, d := range ClaudeProjectDirs(configDir, cwd) {
		p := filepath.Join(d, sessionID+".jsonl")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// ClaudeCandidates lists transcripts for cwd, newest first.
func ClaudeCandidates(configDir, cwd string) []FileInfo {
	var out []FileInfo
	for _, d := range ClaudeProjectDirs(configDir, cwd) {
		ents, err := os.ReadDir(d)
		if err != nil {
			continue
		}
		for _, e := range ents {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
				continue
			}
			if fi, err := e.Info(); err == nil {
				out = append(out, FileInfo{Path: filepath.Join(d, e.Name()), ModTime: fi.ModTime()})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ModTime.After(out[j].ModTime) })
	return out
}

// SessionIDFromPath returns the trailing UUID of a transcript filename.
func SessionIDFromPath(p string) string {
	base := strings.TrimSuffix(filepath.Base(p), ".jsonl")
	if len(base) >= 36 && uuidOnly.MatchString(base[len(base)-36:]) {
		return base[len(base)-36:]
	}
	return ""
}

// CodexHome returns $CODEX_HOME from the agent's env or ~/.codex.
func CodexHome(env map[string]string, home string) string {
	if d := env["CODEX_HOME"]; d != "" {
		return d
	}
	return filepath.Join(home, ".codex")
}

// CodexFromFDs returns an open rollout file, if any.
func CodexFromFDs(targets []string) string {
	for _, t := range targets {
		if codexRollout.MatchString(t) {
			return t
		}
	}
	return ""
}

// CodexIndex caches the cwd recorded in each rollout's session_meta line so
// directories are not re-read every poll.
type CodexIndex struct {
	mu  sync.Mutex
	cwd map[string]string
}

// NewCodexIndex returns an empty index.
func NewCodexIndex() *CodexIndex { return &CodexIndex{cwd: map[string]string{}} }

// Candidates lists rollouts whose session cwd equals cwd, from the day the
// process started through today, newest first.
func (x *CodexIndex) Candidates(codexHome, cwd string, since time.Time) []FileInfo {
	var out []FileInfo
	now := time.Now()
	start := since.Add(-24 * time.Hour)
	if now.Sub(start) > 14*24*time.Hour { // long-lived process: cap the scan
		start = now.Add(-14 * 24 * time.Hour)
	}
	for d := start; !d.After(now.Add(24 * time.Hour)); d = d.Add(24 * time.Hour) {
		dir := filepath.Join(codexHome, "sessions", d.Format("2006"), d.Format("01"), d.Format("02"))
		ents, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range ents {
			if !strings.HasPrefix(e.Name(), "rollout-") || !strings.HasSuffix(e.Name(), ".jsonl") {
				continue
			}
			p := filepath.Join(dir, e.Name())
			if x.sessionCwd(p) != cwd {
				continue
			}
			if fi, err := e.Info(); err == nil {
				out = append(out, FileInfo{Path: p, ModTime: fi.ModTime()})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ModTime.After(out[j].ModTime) })
	return out
}

func (x *CodexIndex) sessionCwd(path string) string {
	x.mu.Lock()
	c, ok := x.cwd[path]
	x.mu.Unlock()
	if ok {
		return c
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	for i := 0; i < 5 && sc.Scan(); i++ {
		var l struct {
			Type    string `json:"type"`
			Payload struct {
				Cwd string `json:"cwd"`
			} `json:"payload"`
		}
		if json.Unmarshal(sc.Bytes(), &l) == nil && l.Type == "session_meta" {
			c = l.Payload.Cwd
			break
		}
	}
	if c != "" { // a just-created file may not have session_meta yet
		x.mu.Lock()
		x.cwd[path] = c
		x.mu.Unlock()
	}
	return c
}
