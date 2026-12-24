//go:build !linux

package provisioner

import "os"

// Reflink is Linux-only so callers copy instead
func tryReflink(dst, src *os.File) bool {
	return false
}
