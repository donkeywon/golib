//go:build windows

package tail

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// isClosedErr reports whether err means the underlying descriptor was closed.
// Windows reports ERROR_INVALID_HANDLE instead of os.ErrClosed after Close.
func isClosedErr(err error) bool {
	return errors.Is(err, os.ErrClosed) || errors.Is(err, windows.ERROR_INVALID_HANDLE)
}
