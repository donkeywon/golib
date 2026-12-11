//go:build !windows

package tail

import (
	"errors"
	"os"
)

// isClosedErr reports whether err means the underlying descriptor was closed.
func isClosedErr(err error) bool {
	return errors.Is(err, os.ErrClosed)
}
