//go:build !linux

package files

import (
	"errors"
	"os"
)

// Falls back to staged copy on non-Linux platforms
func renameInto(dir *os.File, src, name string) error {
	return errors.ErrUnsupported
}
