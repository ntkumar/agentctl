package config

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestOpenShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses Unix paths")
	}
	load := func(body string) (Config, error) {
		p := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(p)
	}
	if c, err := load(`{}`); err != nil || c.OpenShell != nil {
		t.Errorf("off by default: %+v %v", c.OpenShell, err)
	}
	c, err := load(`{"openshell":{"cli":"/opt/openshell","env":{"XDG_CONFIG_HOME":"/x"}}}`)
	if err != nil || c.OpenShell.Interval.Duration != 10*time.Second || c.OpenShell.Env["XDG_CONFIG_HOME"] != "/x" {
		t.Errorf("defaults: %+v %v", c.OpenShell, err)
	}
	if c, err := load(`{"openshell":{"cli":"/opt/openshell","namespace":"x"}}`); err != nil || c.OpenShell.Namespace != "x" {
		t.Errorf("namespace: %+v %v", c.OpenShell, err)
	}
	if c, err := load(`{"interval":"30s","openshell":{"cli":"/opt/openshell"}}`); err != nil || c.OpenShell.Interval.Duration != 30*time.Second {
		t.Errorf("slow scan: %+v %v", c.OpenShell, err)
	}
	for _, bad := range []string{
		`{"openshell":{}}`,
		`{"openshell":{"cli":"openshell"}}`,
		`{"openshell":{"cli":"/opt/openshell","interval":"1s"}}`,
		`{"openshell":{"cli":"/opt/openshell","namespace":"a\u0000b"}}`,
		`{"openshell":{"cli":"/opt/openshell","docker_root":"/x"}}`,
		`{"openshell":{"cli":"/opt/openshell","env":{"A=B":"c"}}}`,
	} {
		if _, err := load(bad); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}
