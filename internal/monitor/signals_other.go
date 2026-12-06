//go:build !unix

package monitor

import "syscall"

// Windows has no SIGSTOP/SIGCONT. Without process discovery no agent ever
// offers pause or resume, so these values are never sent.
const (
	sigStop = syscall.Signal(0x13)
	sigCont = syscall.Signal(0x12)
)
