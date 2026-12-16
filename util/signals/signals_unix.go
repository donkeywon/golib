//go:build unix

package signals

import (
	"os"

	"golang.org/x/sys/unix"
)

var (
	TermSignals = []os.Signal{
		unix.SIGTERM,
	}
	IntSignals = []os.Signal{
		unix.SIGINT,
	}
)
