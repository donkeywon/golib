//go:build unix

package tail

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func mkfifo(t *testing.T) string {
	t.Helper()
	fifo := filepath.Join(t.TempDir(), "fifo")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))
	return fifo
}

// TestNewReaderSeekError covers the Seek failure of NewReader (non-seekable file).
func TestNewReaderSeekError(t *testing.T) {
	fifo := mkfifo(t)

	// keep a writer around so os.Open on the fifo does not block
	w, err := os.OpenFile(fifo, os.O_RDWR, 0)
	require.NoError(t, err)
	defer w.Close()

	_, err = NewReader(fifo, Offset(1))
	require.ErrorContains(t, err, "file seek failed")
}

// TestResetOffsetSeekError covers the Seek failure of resetOffsetIfTruncated and
// the Read path that surfaces it.
func TestResetOffsetSeekError(t *testing.T) {
	fifo := mkfifo(t)

	// a writer that opens and closes immediately: NewReader's os.Open returns,
	// then reads on the fifo report EOF (0, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		f, err := os.OpenFile(fifo, os.O_WRONLY, 0)
		if err == nil {
			_ = f.Close()
		}
	}()

	r, err := NewReader(fifo)
	require.NoError(t, err)
	defer r.Close()
	<-done

	r.offset.Store(10) // pretend we already read past the (zero) size

	truncated, err := r.resetOffsetIfTruncated()
	require.Error(t, err)
	require.False(t, truncated)

	_, err = r.Read(make([]byte, 4))
	require.Error(t, err)
}
