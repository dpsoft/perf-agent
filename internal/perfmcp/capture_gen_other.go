//go:build !linux

package perfmcp

import "os"

// fileGen reports no inode generation outside Linux.
func fileGen(*os.File) (uint32, error) { return 0, errNoGeneration }
