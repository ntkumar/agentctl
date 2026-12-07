// Package systemd interprets what Linux reports about the systemd units that
// processes run in.
package systemd

import "strings"

// Which service manager a unit belongs to.
const (
	ScopeSystem = "system"
	ScopeUser   = "user"
)

// UnitFromCgroup returns the service or scope unit that owns a cgroup v2 path
// such as "/user.slice/user-1000.slice/user@1000.service/app.slice/x.service",
// the manager it belongs to, and the unit's own cgroup path. All are empty when
// the path is not inside a unit, or is only inside a service manager's own
// init.scope.
//
// The outermost unit wins, because a unit may create sub-cgroups with any name.
// The exception is user@UID.service, whose children are the user's units.
func UnitFromCgroup(path string) (unit, scope, cgroup string) {
	scope = ScopeSystem
	parts := strings.Split(path, "/")
	for i, part := range parts {
		if !strings.HasSuffix(part, ".service") && !strings.HasSuffix(part, ".scope") {
			continue // the root, a slice or a plain cgroup
		}
		if scope == ScopeSystem && strings.HasPrefix(part, "user@") && strings.HasSuffix(part, ".service") {
			scope = ScopeUser
			continue
		}
		if part == "init.scope" {
			break
		}
		return part, scope, strings.Join(parts[:i+1], "/")
	}
	return "", "", ""
}
