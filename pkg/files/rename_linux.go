//go:build linux

package files

import (
	"os"

	"golang.org/x/sys/unix"
)

// Renames src into an open directory file descriptor
func renameInto(dir *os.File, src, name string) error {
	return unix.Renameat(unix.AT_FDCWD, src, int(dir.Fd()), name)
}
