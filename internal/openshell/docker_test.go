package openshell

import (
	"strings"
	"testing"
)

// Volume names seen on real sandboxes (OpenShell 0.1.11, since deleted).
func TestChannelVolume(t *testing.T) {
	for id, want := range map[string]string{
		"fe5434ad-ed53-4532-b38b-43e332d136ff": "e4ebc773aaad0094ef864a216b2094d6",
		"f9b2c12b-a200-47d2-97df-6d726826c96e": "acd3e2ec0449ee0e72f3d21695abe02f",
		"1efd2e70-2b84-41c5-9842-3a57dbdeab70": "e86ce2cd383c533e877b67c57d01846b",
	} {
		if got := ChannelVolume("agentctl-test", id); got != "openshell-channel-"+want {
			t.Errorf("%s: %s", id, got)
		}
	}
}

func TestMountedChannel(t *testing.T) {
	const hash = "acd3e2ec0449ee0e72f3d21695abe02f"
	const name = "openshell-channel-" + hash
	line := func(root, point string) string {
		return "812 790 259:2 " + root + " " + point + " rw,relatime master:1 - ext4 /dev/nvme0n1p2 rw\n"
	}
	other := line("/", "/") + line("/var/lib/docker/volumes/openshell-control-"+hash+"/_data", channelMount+"/control")

	for _, prefix := range []string{"/var/lib/docker/volumes", "/volumes", "", "/@/var/lib/docker/volumes", "/home/u/.local/share/docker/volumes"} {
		in := other + line(prefix+"/"+name+"/_data", channelMount)
		if got := MountedChannel([]byte(in)); got != name {
			t.Errorf("prefix %q: %q", prefix, got)
		}
	}
	good := "/var/lib/docker/volumes/" + name + "/_data"
	for what, in := range map[string]string{
		"nothing":        "",
		"control only":   other,
		"other point":    line(good, "/mnt"),
		"short hash":     line(strings.Replace(good, hash, hash[1:], 1), channelMount),
		"long hash":      line(strings.Replace(good, hash, hash+"0", 1), channelMount),
		"upper case":     line(strings.Replace(good, hash, strings.ToUpper(hash), 1), channelMount),
		"no _data":       line(strings.TrimSuffix(good, "/_data"), channelMount),
		"mounted twice":  line(good, channelMount) + line(good, channelMount),
		"covered by tmp": line(good, channelMount) + line("/", channelMount),
	} {
		if got := MountedChannel([]byte(in)); got != "" {
			t.Errorf("%s: %q", what, got)
		}
	}
}
