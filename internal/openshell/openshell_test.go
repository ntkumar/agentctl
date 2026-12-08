package openshell

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func fixed(pages ...string) (Runner, *[][]string) {
	calls := &[][]string{}
	return func(_ context.Context, args ...string) ([]byte, error) {
		*calls = append(*calls, args)
		return []byte(pages[min(len(*calls), len(pages))-1]), nil
	}, calls
}

func TestListRealOutput(t *testing.T) {
	b, err := os.ReadFile("testdata/list.json")
	if err != nil {
		t.Fatal(err)
	}
	run, calls := fixed(string(b))
	got, err := New(run).List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "alpha" || got[0].Phase != "Ready" || got[0].ExitCode != nil ||
		got[0].Workspace != "default" || got[0].CreatedAt == "" || got[0].ID == "" {
		t.Fatalf("got %+v", got)
	}
	if want := []string{"sandbox", "list", "-o", "json", "--color", "never"}; !slices.Equal((*calls)[0], want) {
		t.Errorf("args %q", (*calls)[0])
	}
	if out, _ := json.Marshal(got); strings.Contains(string(out), "REMOVED") {
		t.Errorf("fields that must not be read: %s", out)
	}
}

func TestListPages(t *testing.T) {
	run, calls := fixed(
		`{"sandboxes":[{"name":"b","phase":"Stopped","exit_code":1,"new_field":{}}],"next_page_token":"-x"}`,
		`{"sandboxes":[{"name":"a","phase":"Ready","exit_code":null}],"next_page_token":""}`)
	got, err := New(run).List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "a" || got[1].ExitCode == nil || *got[1].ExitCode != 1 {
		t.Fatalf("got %+v", got)
	}
	if last := (*calls)[1]; last[len(last)-1] != "--page-token=-x" {
		t.Errorf("args %q", last)
	}
}

func TestListFailures(t *testing.T) {
	for name, out := range map[string]string{
		"not JSON":      "Server Status",
		"other shape":   `{"items":[]}`,
		"endless pages": `{"sandboxes":[],"next_page_token":"again"}`,
	} {
		run, _ := fixed(out)
		if got, err := New(run).List(context.Background()); err == nil {
			t.Errorf("%s: no error, got %+v", name, got)
		}
	}
	failing := New(func(context.Context, ...string) ([]byte, error) { return nil, context.DeadlineExceeded })
	if _, err := failing.List(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v", err)
	}
}

func TestCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as the fake CLI")
	}
	script := func(body string) string {
		p := filepath.Join(t.TempDir(), "fake-openshell")
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ctx := context.Background()

	out, err := Command(script(`echo progress >&2; echo "$XDG_CONFIG_HOME $1"`), map[string]string{"XDG_CONFIG_HOME": "/cfg"})(ctx, "$(id)")
	if err != nil || string(out) != "/cfg $(id)\n" {
		t.Errorf("out %q err %v", out, err)
	}

	out, err = Command(script(`echo '{"sandboxes":[]}'; printf '\033[31mno gateway\n  here\n' >&2; exit 1`), nil)(ctx)
	if err == nil || out != nil || !strings.HasSuffix(err.Error(), "[31mno gateway here") || strings.ContainsAny(err.Error(), "\x1b\n") {
		t.Errorf("out %q err %q", out, err)
	}

	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := Command(script(`sleep 10 & wait`), nil)(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("timeout took %v", took)
	}
}
