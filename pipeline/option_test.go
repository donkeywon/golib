package pipeline

import (
	"bufio"
	"bytes"
	"io"
	"testing"

	"github.com/donkeywon/golib/aio"

	"github.com/stretchr/testify/require"
)

func TestBufRead(t *testing.T) {
	tests := []struct {
		name string
		size int
	}{
		{name: "small buffer", size: 4},
		{name: "default size", size: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := BufRead(tt.size)(bytes.NewReader([]byte("hello")))

			br, ok := r.(*bufio.Reader)
			require.True(t, ok, "BufRead must return a *bufio.Reader")

			got, err := io.ReadAll(br)
			require.NoError(t, err)
			require.Equal(t, "hello", string(got))
		})
	}
}

func TestBufWrite(t *testing.T) {
	tests := []struct {
		name string
		size int
	}{
		{name: "small buffer", size: 4},
		{name: "default size", size: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			w := BufWrite(tt.size)(&out)

			bw, ok := w.(*bufio.Writer)
			require.True(t, ok, "BufWrite must return a *bufio.Writer")

			_, err := bw.WriteString("hello")
			require.NoError(t, err)
			require.NoError(t, bw.Flush())
			require.Equal(t, "hello", out.String())
		})
	}
}

func TestAsyncWrite(t *testing.T) {
	tests := []struct {
		name string
		opts []aio.Option
	}{
		{name: "default options"},
		{name: "custom buffer", opts: []aio.Option{aio.BufSize(4), aio.QueueSize(2)}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			w := AsyncWrite(tt.opts...)(&out)

			aw, ok := w.(*aio.AsyncWriter)
			require.True(t, ok, "AsyncWrite must return an *aio.AsyncWriter")

			_, err := aw.Write([]byte("hello"))
			require.NoError(t, err)
			require.NoError(t, aw.Close())
			require.Equal(t, "hello", out.String())
		})
	}
}

func TestTee(t *testing.T) {
	tests := []struct {
		name      string
		sideData  bool
		readForce bool
	}{
		{name: "tees the read data and closes sides gracefully"},
		{name: "tees the read data and closes sides on force", readForce: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			side := &recordingCloser{}

			r := Tee(side)(bytes.NewReader([]byte("hello")))

			// Tee must forward reads unchanged
			got := make([]byte, 5)
			n, err := r.Read(got)
			require.NoError(t, err)
			require.Equal(t, "hello", string(got[:n]))
			require.Equal(t, "hello", side.String(), "side writer must receive the teed bytes")

			// closing the tee reader must close the side writers
			require.NoError(t, closeReader(r, tt.readForce))
			require.True(t, side.closed, "side writer must be closed")
		})
	}
}

func TestTeePanicsOnEmpty(t *testing.T) {
	tests := []struct {
		name    string
		wantMsg string
		build   func()
	}{
		{name: "tee", wantMsg: "empty tee", build: func() { Tee() }},
		{name: "multi write", wantMsg: "empty multi write", build: func() { MultiWrite() }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.PanicsWithValue(t, tt.wantMsg, tt.build)
		})
	}
}

func TestMultiWrite(t *testing.T) {
	tests := []struct {
		name      string
		writeStr  bool
		wantForce bool
	}{
		{name: "writes to primary and sides"},
		{name: "WriteString goes to primary and sides", writeStr: true},
		{name: "force close propagates to sides", writeStr: true, wantForce: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			side := &closerWriter{}
			var out bytes.Buffer

			w := MultiWrite(side)(&out)

			if tt.writeStr {
				n, err := w.(io.StringWriter).WriteString("hello")
				require.NoError(t, err)
				require.Equal(t, 5, n)
			} else {
				n, err := w.Write([]byte("hello"))
				require.NoError(t, err)
				require.Equal(t, 5, n)
			}
			require.Equal(t, "hello", out.String())

			// closing the wrapper must close the side writers
			require.NoError(t, closeWriter(w, tt.wantForce))
			require.True(t, side.closed, "side writer must be closed")
		})
	}
}

// recordingCloser records written bytes and whether it was closed.
type recordingCloser struct {
	buf    bytes.Buffer
	closed bool
}

func (r *recordingCloser) Write(p []byte) (int, error) { return r.buf.Write(p) }
func (r *recordingCloser) String() string              { return r.buf.String() }
func (r *recordingCloser) Close() error                { r.closed = true; return nil }
