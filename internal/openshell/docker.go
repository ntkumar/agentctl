package openshell

// How a process is tied to its sandbox with the Docker driver. Each sandbox's
// container mounts a volume named after the gateway's namespace and the sandbox
// id. The naming is not documented (observed with 0.1.11). If it changes,
// nothing matches; a process is never given the wrong sandbox.

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
)

// DefaultNamespace is the Docker driver's default sandbox_label.
const DefaultNamespace = "default"

const channelMount = "/.openshell/channel"

// The mount's root is a path within its filesystem, not a host path, so only
// the end of it is the same everywhere.
var channelRoot = regexp.MustCompile(`(?:^|/)(openshell-channel-[0-9a-f]{32})/_data$`)

// ChannelVolume is the name of a sandbox's channel volume.
func ChannelVolume(namespace, id string) string {
	sum := sha256.Sum256([]byte(namespace + "\x00" + id))
	return "openshell-channel-" + hex.EncodeToString(sum[:16])
}

// MountedChannel returns the channel volume in the contents of a
// /proc/<pid>/mountinfo file, or "" unless exactly one is mounted in place.
func MountedChannel(mountinfo []byte) string {
	found, count := "", 0
	for line := range strings.Lines(string(mountinfo)) {
		f := strings.Fields(line)
		if len(f) < 5 || f[4] != channelMount {
			continue
		}
		count++
		if m := channelRoot.FindStringSubmatch(f[3]); m != nil {
			found = m[1]
		}
	}
	if count != 1 {
		return ""
	}
	return found
}
