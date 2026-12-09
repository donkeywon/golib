package pipeline

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// errReader always fails with a fixed error.
type errReader struct{ err error }

func (r *errReader) Read([]byte) (int, error) { return 0, r.err }

func newReadyCopyWorker(t *testing.T, r io.Reader, w io.Writer, bufSize int) *copyWorker {
	t.Helper()
	c := NewCopyWorker(bufSize).(*copyWorker)
	if r != nil {
		c.ReadFromReader(r)
	}
	if w != nil {
		c.WriteToWriter(w)
	}
	require.NoError(t, c.Init(context.Background()))
	return c
}

func TestCopyWorker(t *testing.T) {
	tests := []struct {
		name     string
		in       string
		err      error // reader error
		bufSize  int
		newSink  func() io.Writer
		wantOut  string
		wantErr  string
		wantBuf  int
		wantFail bool
	}{
		{
			name:    "copies the whole stream",
			in:      "hello copy",
			bufSize: 4,
			wantOut: "hello copy",
		},
		{
			name:    "zero buffer size falls back to 32KiB",
			in:      "abc",
			bufSize: 0,
			wantOut: "abc",
			wantBuf: 32 * 1024,
		},
		{
			name:    "read error surfaces as copy failed",
			err:     errors.New("read boom"),
			bufSize: 8,
			wantErr: "copy failed",
		},
		{
			name:    "context canceled surfaces as copy canceled",
			err:     context.Canceled,
			bufSize: 8,
			wantErr: "copy canceled",
		},
		{
			name:    "graceful close error is appended",
			in:      "abc",
			bufSize: 8,
			newSink: func() io.Writer { return &closerWriter{err: errors.New("close boom")} },
			wantErr: "close failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer

			var src io.Reader
			if tt.err != nil {
				src = &errReader{err: tt.err}
			} else {
				src = strings.NewReader(tt.in)
			}

			var sink io.Writer = &out
			if tt.newSink != nil {
				sink = tt.newSink()
			}

			c := newReadyCopyWorker(t, src, sink, tt.bufSize)

			err := c.Run(context.Background())

			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
				require.Equal(t, tt.wantOut, out.String())
			}
			if tt.wantBuf > 0 {
				require.Equal(t, tt.wantBuf, c.bufSize)
			}
		})
	}
}

// TestCopyWorkerCancel covers the watchdog path: ctx cancellation aborts the
// in-flight copy and then closes the worker.
func TestCopyWorkerCancel(t *testing.T) {
	tests := []struct {
		name    string
		newSink func() io.Writer
		wantErr string
	}{
		{
			name:    "abort closes cleanly",
			newSink: func() io.Writer { return &bytes.Buffer{} },
		},
		{
			name:    "abort close error is reported",
			newSink: func() io.Writer { return &closerWriter{err: errors.New("force close boom")} },
			wantErr: "close failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pr, pw := io.Pipe()
			defer func() { _ = pw.Close() }()

			c := newReadyCopyWorker(t, pr, tt.newSink(), 8)

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- c.Run(ctx) }()

			time.Sleep(20 * time.Millisecond) // let the copy block on Read
			cancel()

			select {
			case err := <-done:
				require.Error(t, err, "a canceled copy must report an error")
				if tt.wantErr != "" {
					require.ErrorContains(t, err, tt.wantErr)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("Run did not return after cancel")
			}
		})
	}
}

// TestCopyWorkerNilReaderWriter documents that Run requires both ends wired.
func TestCopyWorkerNilReaderWriter(t *testing.T) {
	c := NewCopyWorker(8).(*copyWorker)
	require.NoError(t, c.Init(context.Background()))

	require.Panics(t, func() { _ = c.Run(context.Background()) })
}
