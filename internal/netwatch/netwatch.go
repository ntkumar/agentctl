// Package netwatch attributes established TCP connections to processes and
// flags the ones that go to LLM API endpoints or local model servers.
//
// Limitations (by construction, not bugs):
//   - Only the daemon's network namespace is read; agents inside containers
//     with their own netns are invisible here.
//   - Traffic routed through an HTTP(S) proxy shows the proxy as the peer.
//   - Endpoints fronted by shared CDN IPs can produce false positives; such
//     hosts are marked Shared and reported with confidence "possible".
package netwatch

import (
	"bufio"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Endpoint is a hostname considered an LLM API.
type Endpoint struct {
	Host   string `json:"host"`
	Shared bool   `json:"shared,omitempty"` // IPs shared with non-LLM services
}

// DefaultEndpoints are well-known hosted model APIs.
func DefaultEndpoints() []Endpoint {
	return []Endpoint{
		{Host: "api.anthropic.com"},
		{Host: "api.openai.com", Shared: true},
		{Host: "generativelanguage.googleapis.com", Shared: true},
		{Host: "api.mistral.ai", Shared: true},
		{Host: "api.groq.com", Shared: true},
		{Host: "api.deepseek.com", Shared: true},
		{Host: "openrouter.ai", Shared: true},
		{Host: "api.x.ai", Shared: true},
		{Host: "api.cohere.com", Shared: true},
		{Host: "api.together.xyz", Shared: true},
		{Host: "api.fireworks.ai", Shared: true},
		{Host: "api.perplexity.ai", Shared: true},
	}
}

// DefaultLocalPorts are loopback ports of common local model servers.
func DefaultLocalPorts() map[int]string {
	return map[int]string{11434: "ollama", 1234: "lm-studio"}
}

// Conn is one established connection attributed to a process.
type Conn struct {
	Local      string `json:"local"`
	Remote     string `json:"remote"`
	Host       string `json:"host"`       // matched endpoint or local server name
	Confidence string `json:"confidence"` // "high" | "possible"
	inode      uint64
}

type tcpEntry struct {
	local, remote netip.AddrPort
	inode         uint64
}

const tcpEstablished = "01"

// ReadTCP parses /proc/net/tcp and /proc/net/tcp6 under root, returning
// ESTABLISHED sockets keyed by inode.
func ReadTCP(root string) (map[uint64]tcpEntry, error) {
	out := make(map[uint64]tcpEntry)
	var firstErr error
	for _, name := range []string{"tcp", "tcp6"} {
		f, err := os.Open(filepath.Join(root, "net", name))
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		err = parseTCP(f, out)
		_ = f.Close()
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if len(out) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

func parseTCP(r io.Reader, out map[uint64]tcpEntry) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	first := true
	for sc.Scan() {
		if first { // header
			first = false
			continue
		}
		f := strings.Fields(sc.Text())
		if len(f) < 10 || f[3] != tcpEstablished {
			continue
		}
		l, err1 := parseHexAddrPort(f[1])
		rm, err2 := parseHexAddrPort(f[2])
		ino, err3 := strconv.ParseUint(f[9], 10, 64)
		if err1 != nil || err2 != nil || err3 != nil || ino == 0 {
			continue
		}
		out[ino] = tcpEntry{local: l, remote: rm, inode: ino}
	}
	return sc.Err()
}

// parseHexAddrPort decodes "0100007F:1F90" (IPv4) or a 32-hex-digit IPv6
// address. The kernel prints each 32-bit word in host byte order, which is
// little-endian on every architecture agentctl targets.
func parseHexAddrPort(s string) (netip.AddrPort, error) {
	a, p, ok := strings.Cut(s, ":")
	if !ok {
		return netip.AddrPort{}, fmt.Errorf("bad addr %q", s)
	}
	port, err := strconv.ParseUint(p, 16, 16)
	if err != nil {
		return netip.AddrPort{}, err
	}
	raw, err := hex.DecodeString(a)
	if err != nil {
		return netip.AddrPort{}, err
	}
	if len(raw) != 4 && len(raw) != 16 {
		return netip.AddrPort{}, fmt.Errorf("bad addr len %d", len(raw))
	}
	for i := 0; i < len(raw); i += 4 { // un-swap each 32-bit word
		raw[i], raw[i+1], raw[i+2], raw[i+3] = raw[i+3], raw[i+2], raw[i+1], raw[i]
	}
	addr, _ := netip.AddrFromSlice(raw)
	return netip.AddrPortFrom(addr.Unmap(), uint16(port)), nil
}

// Watcher resolves endpoint hostnames periodically and matches sockets.
type Watcher struct {
	root       string
	endpoints  []Endpoint
	localPorts map[int]string
	resolver   *net.Resolver

	mu       sync.RWMutex
	ipToHost map[netip.Addr]Endpoint
}

// New creates a Watcher. Call Refresh (or RunResolver) before Match.
func New(root string, endpoints []Endpoint, localPorts map[int]string) *Watcher {
	return &Watcher{
		root: root, endpoints: endpoints, localPorts: localPorts,
		resolver: net.DefaultResolver, ipToHost: map[netip.Addr]Endpoint{},
	}
}

// Refresh re-resolves all endpoints. Resolution failures keep the previous
// addresses for that host (DNS hiccups shouldn't blank the detection).
func (w *Watcher) Refresh(ctx context.Context) {
	next := make(map[netip.Addr]Endpoint)
	w.mu.RLock()
	prev := w.ipToHost
	w.mu.RUnlock()
	for _, ep := range w.endpoints {
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		addrs, err := w.resolver.LookupNetIP(rctx, "ip", ep.Host)
		cancel()
		if err != nil {
			for ip, e := range prev {
				if e.Host == ep.Host {
					next[ip] = e
				}
			}
			continue
		}
		for _, a := range addrs {
			next[a.Unmap()] = ep
		}
	}
	w.mu.Lock()
	w.ipToHost = next
	w.mu.Unlock()
}

// RunResolver refreshes every interval until ctx is done.
func (w *Watcher) RunResolver(ctx context.Context, interval time.Duration) {
	w.Refresh(ctx)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.Refresh(ctx)
		}
	}
}

// SetResolvedForTest replaces the resolved endpoint table, so tests need no DNS.
func (w *Watcher) SetResolvedForTest(m map[netip.Addr]Endpoint) {
	w.mu.Lock()
	w.ipToHost = m
	w.mu.Unlock()
}

// Snapshot is the set of LLM-bound sockets, keyed by inode, for one pass.
type Snapshot map[uint64]Conn

// Match reports whether a connection goes to a known LLM endpoint or a local
// model server, and describes it if so. It is the platform-independent core:
// Linux feeds it sockets from /proc/net/tcp, macOS from lsof.
func (w *Watcher) Match(local, remote netip.AddrPort) (Conn, bool) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	c := Conn{Local: local.String(), Remote: remote.String()}
	if ep, ok := w.ipToHost[remote.Addr()]; ok {
		c.Host, c.Confidence = ep.Host, "high"
		if ep.Shared {
			c.Confidence = "possible"
		}
		return c, true
	}
	if name, ok := w.localPorts[int(remote.Port())]; ok && remote.Addr().IsLoopback() {
		c.Host, c.Confidence = name, "high"
		return c, true
	}
	return Conn{}, false
}

// Collect reads TCP tables once and keeps only LLM-bound sockets.
func (w *Watcher) Collect() (Snapshot, error) {
	tcp, err := ReadTCP(w.root)
	if err != nil {
		return nil, err
	}
	out := make(Snapshot)
	for ino, e := range tcp {
		if c, ok := w.Match(e.local, e.remote); ok {
			c.inode = ino
			out[ino] = c
		}
	}
	return out, nil
}

// ForInodes returns the LLM connections among a process's socket inodes.
func (s Snapshot) ForInodes(inodes []uint64) []Conn {
	var out []Conn
	for _, ino := range inodes {
		if c, ok := s[ino]; ok {
			out = append(out, c)
		}
	}
	return out
}
