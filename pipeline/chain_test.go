package pipeline

import (
	"bufio"
	"bytes"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewReaderChain(t *testing.T) {
	var typedNil *os.File

	tests := []struct {
		name     string
		raw      io.Reader
		wrappers []ReaderWrapFunc
		zeroCopy bool
		wantNil  bool
		wantSkip bool
		wantTop  string
	}{
		{name: "nil raw", raw: nil, wantNil: true},
		{name: "typed nil raw", raw: typedNil, wantNil: true},
		{name: "plain raw", raw: strings.NewReader("data"), wantTop: "data"},
		{
			name:     "os file zero copy skips abort",
			raw:      func() io.Reader { pr, _, _ := os.Pipe(); return pr }(),
			zeroCopy: true,
			wantSkip: true,
		},
		{
			name:     "os file non zero copy",
			raw:      func() io.Reader { pr, _, _ := os.Pipe(); return pr }(),
			zeroCopy: false,
		},
		{
			name:     "wrapper layer present disables skip",
			raw:      func() io.Reader { pr, _, _ := os.Pipe(); return pr }(),
			wrappers: []ReaderWrapFunc{BufRead(512)},
			zeroCopy: true,
			wantTop:  "bufio",
		},
		{
			name:     "nil wrapper skipped",
			raw:      strings.NewReader("data"),
			wrappers: []ReaderWrapFunc{nil},
			wantTop:  "data",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := newReaderChain(tc.raw, tc.wrappers, tc.zeroCopy)
			if tc.wantNil {
				assert.Empty(t, c.layers)
				assert.Nil(t, c.reader())
				return
			}
			require.NotEmpty(t, c.layers)
			assert.Equal(t, tc.wantSkip, c.skipAbortRaw)
			if tc.wantTop != "" {
				if tc.wantTop == "bufio" {
					_, ok := c.reader().(*bufio.Reader)
					assert.True(t, ok)
				} else {
					assert.Equal(t, tc.wantTop, readAllT(t, c.reader()))
				}
			}
		})
	}
}

func TestNewWriterChain(t *testing.T) {
	var typedNil *os.File

	tests := []struct {
		name     string
		raw      io.Writer
		wrappers []WriterWrapFunc
		zeroCopy bool
		wantNil  bool
		wantSkip bool
	}{
		{name: "nil raw", raw: nil, wantNil: true},
		{name: "typed nil raw", raw: typedNil, wantNil: true},
		{
			name:     "os file zero copy skips abort",
			raw:      func() io.Writer { _, pw, _ := os.Pipe(); return pw }(),
			zeroCopy: true,
			wantSkip: true,
		},
		{
			name:     "wrapper layer present disables skip",
			raw:      func() io.Writer { _, pw, _ := os.Pipe(); return pw }(),
			wrappers: []WriterWrapFunc{BufWrite(512)},
			zeroCopy: true,
		},
		{name: "nil wrapper skipped", raw: &bytes.Buffer{}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := newWriterChain(tc.raw, tc.wrappers, tc.zeroCopy)
			if tc.wantNil {
				assert.Empty(t, c.layers)
				assert.Nil(t, c.writer())
				return
			}
			require.NotEmpty(t, c.layers)
			assert.Equal(t, tc.wantSkip, c.skipAbortRaw)
			assert.NotNil(t, c.writer())
		})
	}
	t.Run("empty chains are no-ops", func(t *testing.T) {
		rc := newReaderChain(nil, nil, false)
		wc := newWriterChain(nil, nil, false)

		require.NoError(t, rc.closeRaw(false))
		require.NoError(t, rc.close(false))
		require.NoError(t, wc.closeRaw(false))
		require.NoError(t, wc.close(false))
		rc.abortAsync()
		wc.abortAsync()
	})

	t.Run("writer nil wrapper skipped", func(t *testing.T) {
		c := newWriterChain(&bytes.Buffer{}, []WriterWrapFunc{nil, BufWrite(64)}, false)
		require.Len(t, c.layers, 2, "nil wrapper 不产生层")
	})

	t.Run("close os pipe with error", func(t *testing.T) {
		err := closeSetupOnErr([]io.Closer{&failingCloser{err: errBoom}}, nil, nil)
		require.Error(t, err)
	})
}

func TestReaderChainAbort(t *testing.T) {
	t.Run("skip aborts nothing", func(t *testing.T) {
		pr, pw, err := os.Pipe()
		require.NoError(t, err)
		defer pw.Close()

		c := newReaderChain(pr, nil, true)
		require.True(t, c.skipAbortRaw)

		c.abortAsync()
		// 未被关闭: 写入并读回仍成功
		go func() { _, _ = pw.Write([]byte("x")) }()
		buf := make([]byte, 1)
		_, err = io.ReadFull(c.reader(), buf)
		require.NoError(t, err)
		assert.Equal(t, "x", string(buf))
	})

	t.Run("normal abort closes raw and unblocks reader", func(t *testing.T) {
		pr, pw := io.Pipe()
		c := newReaderChain(pr, nil, false)

		unblocked := make(chan error, 1)
		go func() {
			buf := make([]byte, 1)
			_, err := pr.Read(buf)
			unblocked <- err
		}()
		c.abortAsync()

		err := <-unblocked
		require.Error(t, err, "abort 后阻塞读必须被解开")
		_ = pw
	})
}

func TestWriterChainAbort(t *testing.T) {
	t.Run("normal abort closes raw and unblocks writer", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer pr.Close()
		c := newWriterChain(pw, nil, false)

		unblocked := make(chan error, 1)
		go func() {
			_, err := pw.Write(make([]byte, 1))
			unblocked <- err
		}()
		c.abortAsync()

		err := <-unblocked
		require.Error(t, err, "abort 后阻塞写必须被解开")
	})
}

func TestChainCloseOnce(t *testing.T) {
	t.Run("reader close runs once", func(t *testing.T) {
		cc := &countCloser{}
		c := newReaderChain(cc, nil, false)

		require.NoError(t, c.close(false))
		require.NoError(t, c.close(true))
		assert.Equal(t, 1, cc.n, "closeOnce 必须保证只关一次")
	})

	t.Run("writer close runs once", func(t *testing.T) {
		cc := &countCloser{}
		c := newWriterChain(cc, nil, false)

		require.NoError(t, c.close(false))
		require.NoError(t, c.close(true))
		assert.Equal(t, 1, cc.n)
	})
}

func TestChainCloseOrderAndErrors(t *testing.T) {
	t.Run("reader graceful closes outer first then raw", func(t *testing.T) {
		outer := &closerReaderT{}
		raw := &countCloser{}
		c := newReaderChain(raw, []ReaderWrapFunc{func(r io.Reader) io.Reader { return outer }}, false)

		require.NoError(t, c.close(false))
		assert.True(t, outer.closed)
		assert.Equal(t, 1, raw.n)
	})

	t.Run("reader raw close error surfaced", func(t *testing.T) {
		cc := &countCloser{err: errBoom}
		c := newReaderChain(cc, nil, false)
		err := c.close(false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "close reader failed")
	})

	t.Run("writer graceful flushes then closes", func(t *testing.T) {
		f := &flusherNoErrT{}
		cc := &countCloser{}
		c := newWriterChain(cc, []WriterWrapFunc{func(w io.Writer) io.Writer { return f }}, false)

		require.NoError(t, c.close(false))
		assert.Equal(t, 1, f.n)
		assert.Equal(t, 1, cc.n)
	})

	t.Run("writer force skips flush", func(t *testing.T) {
		f := &flusherNoErrT{}
		cc := &countCloser{}
		c := newWriterChain(cc, []WriterWrapFunc{func(w io.Writer) io.Writer { return f }}, false)

		require.NoError(t, c.close(true))
		assert.Zero(t, f.n, "force 关闭不得 flush")
		assert.Equal(t, 1, cc.n)
	})
}

func TestCloseWriters(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		require.NoError(t, closeWriters(nil, false))
		require.NoError(t, closeWriters(nil, true))
	})

	t.Run("collects all errors", func(t *testing.T) {
		err := closeWriters([]io.Writer{
			&failingCloser{err: errBoom},
			&failingCloser{err: nil},
		}, false)
		require.Error(t, err)
	})
}

func TestCloseReaders(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		require.NoError(t, closeReaders(nil, false))
		require.NoError(t, closeReaders(nil, true))
	})

	t.Run("collects errors", func(t *testing.T) {
		err := closeReaders([]io.Reader{&failingCloser{err: errBoom}}, false)
		require.Error(t, err)
	})
}

func TestCloseWriter(t *testing.T) {
	tests := []struct {
		name      string
		w         io.Writer
		force     bool
		wantErr   bool
		wantPanic bool
		check     func(t *testing.T, w io.Writer)
	}{
		{name: "nil", w: nil},
		{name: "typed nil", w: (*closerWriterT)(nil)},
		{name: "flusher ok", w: &flusherErr{}, check: func(t *testing.T, w io.Writer) { assert.Equal(t, 1, w.(*flusherErr).n) }},
		{name: "flusher error", w: &flusherErr{err: errBoom}, wantErr: true},
		{name: "flusher force skips flush", w: &flusherErr{}, force: true, check: func(t *testing.T, w io.Writer) { assert.Zero(t, w.(*flusherErr).n) }},
		{name: "flusher noerr ok", w: &flusherNoErrT{}, check: func(t *testing.T, w io.Writer) { assert.Equal(t, 1, w.(*flusherNoErrT).n) }},
		{name: "flusher noerr force skips", w: &flusherNoErrT{}, force: true, check: func(t *testing.T, w io.Writer) { assert.Zero(t, w.(*flusherNoErrT).n) }},
		{name: "closer ok", w: &closerWriterT{}, check: func(t *testing.T, w io.Writer) { assert.True(t, w.(*closerWriterT).closed) }},
		{name: "closer error", w: &closerWriterT{err: errBoom}, wantErr: true},
		{name: "closer panic recovered", w: &panickingCloser{}, wantErr: true},
		{
			name: "pipe writer force",
			w: func() io.Writer {
				_, pw := io.Pipe()
				return pw
			}(),
			force: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := closeWriter(tc.w, tc.force)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			if tc.check != nil {
				tc.check(t, tc.w)
			}
		})
	}

	t.Run("pipe writer graceful close error", func(t *testing.T) {
		old := closePipeWriterGraceful
		closePipeWriterGraceful = func(*io.PipeWriter) error { return errBoom }
		defer func() { closePipeWriterGraceful = old }()

		_, pw := io.Pipe()
		err := closeWriter(pw, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "close writer failed")
	})
}

func TestCloseReader(t *testing.T) {
	tests := []struct {
		name    string
		r       io.Reader
		wantErr bool
		check   func(t *testing.T, r io.Reader)
	}{
		{name: "nil", r: nil},
		{name: "typed nil", r: (*closerReaderT)(nil)},
		{name: "non closer", r: strings.NewReader("x")},
		{name: "closer ok", r: &closerReaderT{}, check: func(t *testing.T, r io.Reader) { assert.True(t, r.(*closerReaderT).closed) }},
		{name: "closer error", r: &closerReaderT{err: errBoom}, wantErr: true},
		{name: "closer panic recovered", r: &panickingCloser{}, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := closeReader(tc.r, false)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			if tc.check != nil {
				tc.check(t, tc.r)
			}
		})
	}
}

func readAllT(t *testing.T, r io.Reader) string {
	t.Helper()
	bs, err := io.ReadAll(r)
	require.NoError(t, err)
	return string(bs)
}
