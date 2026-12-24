//go:build windows

package files

import "os"

// Returns false on Windows where POSIX ownership is unsupported
func Owner(path string) (int, int, bool) {
	return 0, 0, false
}

func lownerOf(path string) (int, int, bool) {
	return 0, 0, false
}

func infoOwner(info os.FileInfo) (int, int, bool) {
	return 0, 0, false
}
