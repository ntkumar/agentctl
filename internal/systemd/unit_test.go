package systemd

import "testing"

func TestUnitFromCgroup(t *testing.T) {
	const mgr = "/user.slice/user-1000.slice/user@1000.service"
	for _, c := range []struct{ path, unit, scope string }{
		{mgr + "/app.slice/my-agent.service", "my-agent.service", "user"},
		{mgr + "/app.slice/app-term-12.scope", "app-term-12.scope", "user"},
		{mgr + `/app.slice/app-x\x2dy@1a.service`, `app-x\x2dy@1a.service`, "user"},
		// sub-cgroups made by the unit itself, even ones named like units
		{mgr + "/app.slice/my-agent.service/workers", "my-agent.service", "user"},
		{mgr + "/app.slice/my-agent.service/inner.scope", "my-agent.service", "user"},
		{"/system.slice/ollama.service", "ollama.service", "system"},
		{"/system.slice/docker-0f3a.scope", "docker-0f3a.scope", "system"},
		{"/user.slice/user-1000.slice/session-2.scope", "session-2.scope", "system"},
		// not in a unit of its own
		{mgr, "", ""},
		{mgr + "/init.scope", "", ""},
		{"/init.scope", "", ""},
		{"/user.slice", "", ""},
		{"/docker/0f3a", "", ""},
		{"/", "", ""},
		{"", "", ""},
	} {
		if unit, scope := UnitFromCgroup(c.path); unit != c.unit || scope != c.scope {
			t.Errorf("UnitFromCgroup(%q) = %q, %q; want %q, %q", c.path, unit, scope, c.unit, c.scope)
		}
	}
}
