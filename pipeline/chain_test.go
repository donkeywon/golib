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

// pipeReaderT / pipeWriterT 创建 os.Pipe 的一端并注册 cleanup, 避免表驱动
// 字面量里丢弃另一端导致 fd 泄漏。
func pipeReaderT(t *testing.T) io.Reader {
	t.Helper()
	pr, pw, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pr.Close() })
	t.Cleanup(func() { _ = pw.Close() })
	return pr
}

func pipeWriterT(t *testing.T) io.Writer {
	t.Helper()
	pr, pw, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pr.Close() })
	t.Cleanup(func() { _ = pw.Close() })
	return pw
}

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
			raw:      pipeReaderT(t),
			zeroCopy: true,
			wantSkip: true,
		},
		{
			name:     "os file non zero copy",
			raw:      pipeReaderT(t),
			zeroCopy: false,
		},
		{
			name:     "wrapper layer present disables skip",
			raw:      pipeReaderT(t),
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
				assert.Nil(t, c.outer())
				return
			}
			require.NotEmpty(t, c.layers)
			assert.Equal(t, tc.wantSkip, c.skipAbortRaw)
			if tc.wantTop != "" {
				if tc.wantTop == "bufio" {
					_, ok := c.outer().(*bufio.Reader)
					assert.True(t, ok)
				} else {
					assert.Equal(t, tc.wantTop, readAllT(t, c.outer()))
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
			raw:      pipeWriterT(t),
			zeroCopy: true,
			wantSkip: true,
		},
		{
			name:     "wrapper layer present disables skip",
			raw:      pipeWriterT(t),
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
				assert.Nil(t, c.outer())
				return
			}
			require.NotEmpty(t, c.layers)
			assert.Equal(t, tc.wantSkip, c.skipAbortRaw)
			assert.NotNil(t, c.outer())
		})
	}
	t.Run("empty chains are no-ops", func(t *testing.T) {
		rc := newReaderChain(nil, nil, false)
		wc := newWriterChain(nil, nil, false)

		require.NoError(t, rc.close(nil))
		require.NoError(t, wc.close(nil))
		rc.abortAsync(nil)
		wc.abortAsync(nil)
	})

	t.Run("writer nil wrapper skipped", func(t *testing.T) {
		c := newWriterChain(&bytes.Buffer{}, []WriterWrapFunc{nil, BufWrite(64)}, false)
		require.Len(t, c.layers, 2, "nil wrapper 不产生层")
	})

	t.Run("close os pipe with error", func(t *testing.T) {
		err := closeSetupOnErr([]io.Closer{&failingCloser{err: errBoom}}, nil, nil, errBoom)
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

		c.abortAsync(nil)
		// 未被关闭: 写入并读回仍成功
		go func() { _, _ = pw.Write([]byte("x")) }()
		buf := make([]byte, 1)
		_, err = io.ReadFull(c.outer(), buf)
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
		c.abortAsync(nil)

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
		c.abortAsync(nil)

		err := <-unblocked
		require.Error(t, err, "abort 后阻塞写必须被解开")
	})
}

func TestChainCloseOnce(t *testing.T) {
	t.Run("reader close runs once", func(t *testing.T) {
		cc := &countCloser{}
		c := newReaderChain(cc, nil, false)

		require.NoError(t, c.close(nil))
		require.NoError(t, c.close(errBoom))
		assert.Equal(t, 1, cc.n, "closeOnce 必须保证只关一次")
	})

	t.Run("writer close runs once", func(t *testing.T) {
		cc := &countCloser{}
		c := newWriterChain(cc, nil, false)

		require.NoError(t, c.close(nil))
		require.NoError(t, c.close(errBoom))
		assert.Equal(t, 1, cc.n)
	})
}

func TestChainCloseOrderAndErrors(t *testing.T) {
	t.Run("reader graceful closes outer first then raw", func(t *testing.T) {
		outer := &closerReaderT{}
		raw := &countCloser{}
		c := newReaderChain(raw, []ReaderWrapFunc{func(r io.Reader) io.Reader { return outer }}, false)

		require.NoError(t, c.close(nil))
		assert.True(t, outer.closed)
		assert.Equal(t, 1, raw.n)
	})

	t.Run("reader raw close error surfaced", func(t *testing.T) {
		cc := &countCloser{err: errBoom}
		c := newReaderChain(cc, nil, false)
		err := c.close(nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "close reader failed")
	})

	t.Run("writer graceful flushes then closes", func(t *testing.T) {
		f := &flusherNoErrT{}
		cc := &countCloser{}
		c := newWriterChain(cc, []WriterWrapFunc{func(w io.Writer) io.Writer { return f }}, false)

		require.NoError(t, c.close(nil))
		assert.Equal(t, 1, f.n)
		assert.Equal(t, 1, cc.n)
	})

	t.Run("writer force skips flush", func(t *testing.T) {
		f := &flusherNoErrT{}
		cc := &countCloser{}
		c := newWriterChain(cc, []WriterWrapFunc{func(w io.Writer) io.Writer { return f }}, false)

		require.NoError(t, c.close(errBoom))
		assert.Zero(t, f.n, "force 关闭不得 flush")
		assert.Equal(t, 1, cc.n)
	})
}

func TestCloseWriters(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		require.NoError(t, closeWriters(nil, nil))
		require.NoError(t, closeWriters(nil, errBoom))
	})

	t.Run("collects all errors", func(t *testing.T) {
		err := closeWriters([]io.Writer{
			&failingCloser{err: errBoom},
			&failingCloser{err: nil},
		}, nil)
		require.Error(t, err)
	})
}

func TestCloseReaders(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		require.NoError(t, closeReaders(nil, nil))
		require.NoError(t, closeReaders(nil, errBoom))
	})

	t.Run("collects errors", func(t *testing.T) {
		err := closeReaders([]io.Reader{&failingCloser{err: errBoom}}, nil)
		require.Error(t, err)
	})
}

func TestCloseWriter(t *testing.T) {
	tests := []struct {
		name      string
		w         io.Writer
		cause     error
		wantErr   bool
		wantPanic bool
		check     func(t *testing.T, w io.Writer)
	}{
		{name: "nil", w: nil},
		{name: "typed nil", w: (*closerWriterT)(nil)},
		{name: "flusher ok", w: &flusherErr{}, check: func(t *testing.T, w io.Writer) { assert.Equal(t, 1, w.(*flusherErr).n) }},
		{name: "flusher error", w: &flusherErr{err: errBoom}, wantErr: true},
		{name: "flusher force skips flush", w: &flusherErr{}, cause: errBoom, check: func(t *testing.T, w io.Writer) { assert.Zero(t, w.(*flusherErr).n) }},
		{name: "flusher noerr ok", w: &flusherNoErrT{}, check: func(t *testing.T, w io.Writer) { assert.Equal(t, 1, w.(*flusherNoErrT).n) }},
		{name: "flusher noerr force skips", w: &flusherNoErrT{}, cause: errBoom, check: func(t *testing.T, w io.Writer) { assert.Zero(t, w.(*flusherNoErrT).n) }},
		{name: "closer ok", w: &closerWriterT{}, check: func(t *testing.T, w io.Writer) { assert.True(t, w.(*closerWriterT).closed) }},
		{name: "closer error", w: &closerWriterT{err: errBoom}, wantErr: true},
		{name: "closer panic recovered", w: &panickingCloser{}, wantErr: true},
		{
			name: "closeWithError graceful closes",
			w:    &closeWithErrorT{},
			check: func(t *testing.T, w io.Writer) {
				assert.True(t, w.(*closeWithErrorT).closed)
				assert.False(t, w.(*closeWithErrorT).aborted)
			},
		},
		{
			name:  "closeWithError force aborts with cause",
			w:     &closeWithErrorT{},
			cause: errBoom,
			check: func(t *testing.T, w io.Writer) {
				cwe := w.(*closeWithErrorT)
				assert.True(t, cwe.aborted, "force 必须走 CloseWithError 而不是 Close")
				assert.False(t, cwe.closed)
				assert.ErrorIs(t, cwe.cause, errBoom, "必须把真实 cause 传下去")
			},
		},
		{name: "closeWithError error surfaced", w: &closeWithErrorT{err: errBoom}, cause: errBoom, wantErr: true},
		{
			name: "pipe writer force",
			w: func() io.Writer {
				_, pw := io.Pipe()
				return pw
			}(),
			cause: errBoom,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := closeWriter(tc.w, tc.cause)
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
}

func TestCloseReader(t *testing.T) {
	tests := []struct {
		name    string
		r       io.Reader
		cause   error
		wantErr bool
		check   func(t *testing.T, r io.Reader)
	}{
		{name: "nil", r: nil},
		{name: "typed nil", r: (*closerReaderT)(nil)},
		{name: "non closer", r: strings.NewReader("x")},
		{name: "closer ok", r: &closerReaderT{}, check: func(t *testing.T, r io.Reader) { assert.True(t, r.(*closerReaderT).closed) }},
		{name: "closer error", r: &closerReaderT{err: errBoom}, wantErr: true},
		{name: "closer panic recovered", r: &panickingCloser{}, wantErr: true},
		{
			name: "closeWithError graceful closes",
			r:    &closeWithErrorT{},
			check: func(t *testing.T, r io.Reader) {
				assert.True(t, r.(*closeWithErrorT).closed)
				assert.False(t, r.(*closeWithErrorT).aborted)
			},
		},
		{
			name:  "closeWithError force aborts with cause",
			r:     &closeWithErrorT{},
			cause: errBoom,
			check: func(t *testing.T, r io.Reader) {
				cwe := r.(*closeWithErrorT)
				assert.True(t, cwe.aborted, "force 必须走 CloseWithError")
				assert.False(t, cwe.closed)
				assert.ErrorIs(t, cwe.cause, errBoom)
			},
		},
		{name: "closeWithError error surfaced", r: &closeWithErrorT{err: errBoom}, cause: errBoom, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := closeReader(tc.r, tc.cause)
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
