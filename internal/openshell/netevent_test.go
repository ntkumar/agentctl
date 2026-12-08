package openshell

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

const ocsf = "[1796733555.815] [sandbox] [OCSF ] [ocsf] "

func TestParseNetEvent(t *testing.T) {
	// The shapes seen from OpenShell 0.1.11, then hostile variations.
	for body, want := range map[string]string{
		"NET:OPEN [INFO] ALLOWED /usr/bin/curl(100) -> example.com:443 [policy:test_site engine:opa]":                                                                                                                              "allowed curl → example.com:443",
		"NET:OPEN [MED] DENIED /usr/bin/bash(82) -> example.com:443 [reason:transparent_tcp_policy_denied]":                                                                                                                        "denied bash → example.com:443",
		"NET:REFUSE [MED] DENIED example.net [reason:policy_dns_ineligible]":                                                                                                                                                       "denied name lookup example.net",
		"HTTP:GET [INFO] ALLOWED GET https://example.com/ [policy:test_site engine:l7] [http_event_kind:decision request_sequence:1]":                                                                                              "allowed GET https://example.com",
		"HTTP:POST [MED] DENIED POST http://example.com/path [policy:test_site engine:l7] [http_event_kind:decision request_sequence:1 reason:L7_REQUEST deny POST example.com:80/path reason=POST /path not permitted by policy]": "denied POST http://example.com",
		"HTTP:POST [MED] DENIED POST https://user:pw@example.com:8443/a/secret?token=abc [reason:l7]":                                                                                                                              "denied POST https://example.com:8443",
		"NET:OPEN [MED] DENIED /tmp/a] [b -> x(7) -> example.com:443 [reason:x]":                                                                                                                                                   "denied a] [b -> x → example.com:443",
		"NET:OPEN [MED] DENIED /bin/\x1b[31mevil\u202e(7) -> exa\x07mple.com:443 [reason:x]":                                                                                                                                       "denied [31mevil → example.com:443",
		"NET:OPEN [INFO] 127.0.0.1:17670":              "",
		"NET:LISTEN [INFO] 127.0.0.1:3128":             "",
		"HTTP:GET [INFO] ALLOWED GET ::bad [policy:p]": "",
		"CONFIG:OBSERVATION [INFO] something":          "",
	} {
		got := ""
		if e, ok := ParseNetEvent(ocsf + body); ok {
			got = e.String()
			if !e.At.Equal(time.UnixMilli(1796733555815)) {
				t.Errorf("%q: time %v", body, e.At)
			}
		}
		if got != want {
			t.Errorf("%q:\n got %q\nwant %q", body, got, want)
		}
	}
	long, ok := ParseNetEvent(ocsf + "NET:REFUSE [MED] DENIED " + strings.Repeat("a", 5000) + " [reason:x]")
	if !ok || len([]rune(long.Target)) != maxHost+1 {
		t.Errorf("long name: %d", len(long.Target))
	}
	// The supervisor logs the sandbox's command, which can quote a decision.
	for _, bad := range []string{"", "Warning: log buffer", `[1.000] [sandbox] [INFO ] [openshell_supervisor] Starting sandbox supervision command=["echo", "[1.000] [sandbox] [OCSF ] [ocsf] NET:REFUSE [MED] DENIED a [reason:x]"]`, "[1.000] [gateway] [OCSF ] [ocsf] NET:REFUSE [MED] DENIED a [reason:x]"} {
		if _, ok := ParseNetEvent(bad); ok {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestFollow(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as the fake CLI")
	}
	script := filepath.Join(t.TempDir(), "fake-openshell")
	body := "#!/bin/sh\necho \"$@\"\nhead -c 100000 /dev/zero | tr '\\0' x; echo\necho after\nif [ \"$2\" = wait ]; then sleep 30 & wait; fi\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	logs := NewLogs(script, nil)
	var got []string
	err := logs.Follow(context.Background(), "alpha", func(s string) { got = append(got, s) })
	if want := []string{"logs alpha --tail --source sandbox -n 20 --color never", "after"}; err == nil || !slices.Equal(got, want) {
		t.Errorf("err %v, lines %.80q", err, got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := logs.Follow(ctx, "wait", func(string) {}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("cancel took %v", took)
	}

	for _, name := range []string{"", "-x", "--gateway=evil", "a\nb"} {
		if err := logs.Follow(context.Background(), name, func(string) { t.Errorf("ran for %q", name) }); err == nil {
			t.Errorf("%q accepted", name)
		}
	}
}
