package openshell

import (
	"os/exec"
	"syscall"
)

// dieWithParent stops a follower outliving a daemon that was killed.
func dieWithParent(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}
