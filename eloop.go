//go:build !plan9

package fastzip

import (
	"errors"
	"syscall"
)

// isSymlinkLoop reports whether err is caused by too many levels of symbolic
// links.
func isSymlinkLoop(err error) bool {
	return errors.Is(err, syscall.ELOOP)
}
