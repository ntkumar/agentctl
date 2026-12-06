//go:build !unix

package procfs

// dirOwner has no meaning off Unix; procfs is only used on Linux.
func dirOwner(string) uint32 { return 0 }
