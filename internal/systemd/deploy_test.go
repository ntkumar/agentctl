package systemd

import (
	"os"
	"strings"
	"testing"
)

// The shipped unit must not sandbox the daemon into its own user namespace: it
// would start fine but see no working directory or session of any agent.
func TestShippedUnitCanInspectProcesses(t *testing.T) {
	data, err := os.ReadFile("../../deploy/agentctl.service")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		key, _, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || strings.HasPrefix(key, "#") {
			continue
		}
		for _, prefix := range []string{"Protect", "Private", "ProcSubset", "ReadOnly", "ReadWrite", "Inaccessible", "Bind", "TemporaryFileSystem", "MountAPIVFS", "RootDirectory", "RootImage"} {
			if strings.HasPrefix(key, prefix) {
				t.Errorf("%s= needs a namespace that hides other processes' details", key)
			}
		}
	}
}
