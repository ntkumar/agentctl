//go:build !linux

package openshell

import "os/exec"

func dieWithParent(*exec.Cmd) {}
