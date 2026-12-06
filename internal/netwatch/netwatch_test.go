package netwatch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseHexAddrPort(t *testing.T) {
	cases := map[string]string{
		"0100007F:1F90":                         "127.0.0.1:8080",
		"0A01A8C0:01BB":                         "192.168.1.10:443",
		"00000000000000000000000001000000:0050": "[::1]:80",
		"0000000000000000FFFF00000100007F:2CAA": "127.0.0.1:11434", // v4-mapped
	}
	for in, want := range cases {
		got, err := parseHexAddrPort(in)
		if err != nil || got.String() != want {
			t.Errorf("%s: got %v,%v want %s", in, got, err, want)
		}
	}
}

const tcpFixture = `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 0100007F:9C40 0100007F:2CAA 01 00000000:00000000 00:00000000 00000000  1000        0 111 1 0 20 4 30 10 -1
   1: 0A01A8C0:D000 0A68A3A0:01BB 01 00000000:00000000 00:00000000 00000000  1000        0 222 1 0 20 4 30 10 -1
   2: 0A01A8C0:D001 08080808:01BB 01 00000000:00000000 00:00000000 00000000  1000        0 333 1 0 20 4 30 10 -1
   3: 0100007F:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 444 1 0 20 4 30 10 -1
`

func TestCollect(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "net"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "net", "tcp"), []byte(tcpFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	w := New(root, nil, DefaultLocalPorts())
	ip, _ := parseHexAddrPort("0A68A3A0:01BB")
	w.ipToHost[ip.Addr()] = Endpoint{Host: "api.anthropic.com"}
	snap, err := w.Collect()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap) != 2 {
		t.Fatalf("want 2 LLM sockets, got %d: %+v", len(snap), snap)
	}
	if c := snap[111]; c.Host != "ollama" || !strings.HasPrefix(c.Remote, "127.0.0.1:") {
		t.Errorf("ollama conn: %+v", c)
	}
	if c := snap[222]; c.Host != "api.anthropic.com" || c.Confidence != "high" {
		t.Errorf("anthropic conn: %+v", c)
	}
	if got := snap.ForInodes([]uint64{5, 222, 333}); len(got) != 1 {
		t.Errorf("ForInodes: %+v", got)
	}
}
