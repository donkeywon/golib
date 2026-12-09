package pipeline

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// ── test doubles ──

type plainWriter struct{ n int }

func (w *plainWriter) Write(p []byte) (int, error) { w.n += len(p); return len(p), nil }

type closerWriter struct {
	closed bool
	err    error
	panic  bool
}

func (w *closerWriter) Write(p []byte) (int, error) { return len(p), nil }

func (w *closerWriter) Close() error {
	if w.panic {
		panic("close writer panic")
	}
	w.closed = true
	return w.err
}

type flusherWriter struct {
	flushed bool
	err     error
}

func (w *flusherWriter) Write(p []byte) (int, error) { return len(p), nil }

func (w *flusherWriter) Flush() error {
	w.flushed = true
	return w.err
}

type flusherNoErrWriter struct{ flushed bool }

func (w *flusherNoErrWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *flusherNoErrWriter) Flush()                      { w.flushed = true }

type plainReader struct{ s string }

func (r *plainReader) Read(p []byte) (int, error) {
	if r.s == "" {
		return 0, io.EOF
	}
	n := copy(p, r.s)
	r.s = r.s[n:]
	return n, nil
}

type closerReader struct {
	closed bool
	err    error
	panic  bool
}

func (r *closerReader) Read([]byte) (int, error) { return 0, io.EOF }

func (r *closerReader) Close() error {
	if r.panic {
		panic("close reader panic")
	}
	r.closed = true
	return r.err
}

// sideCloserWriter / sideCloserReader exercise the sideCloser branch of
// closeWriter / closeReader.
type sideCloserWriter struct {
	called bool
	force  bool
	sides  []io.Writer
}

func (s *sideCloserWriter) Write(p []byte) (int, error) { return len(p), nil }

func (s *sideCloserWriter) closeSides(force bool) error {
	s.called, s.force = true, force
	return closeWriters(s.sides, force)
}

type sideCloserReader struct {
	called bool
	force  bool
	err    error
}

func (s *sideCloserReader) Read([]byte) (int, error) { return 0, io.EOF }

func (s *sideCloserReader) closeSides(force bool) error {
	s.called, s.force = true, force
	return s.err
}

// orderLog records the close order of the layered writers/readers.
type orderLog struct {
	mu  sync.Mutex
	seq []string
}

func (o *orderLog) add(s string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.seq = append(o.seq, s)
}

func (o *orderLog) get() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.seq...)
}

type orderWriter struct {
	name string
	log  *orderLog
}

func (w *orderWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *orderWriter) Close() error                { w.log.add(w.name); return nil }

type orderReader struct {
	name string
	log  *orderLog
}

func (r *orderReader) Read([]byte) (int, error) { return 0, io.EOF }
func (r *orderReader) Close() error             { r.log.add(r.name); return nil }

func wrapW(name string, log *orderLog) WriterWrapFunc {
	return func(io.Writer) io.Writer { return &orderWriter{name: name, log: log} }
}

func wrapR(name string, log *orderLog) ReaderWrapFunc {
	return func(io.Reader) io.Reader { return &orderReader{name: name, log: log} }
}

// ── closeWriter ──

func TestCloseWriter(t *testing.T) {
	tests := []struct {
		name    string
		force   bool
		newW    func() io.Writer
		wantErr string
		check   func(t *testing.T, w io.Writer)
	}{
		{
			name: "closer ok",
			newW: func() io.Writer { return &closerWriter{} },
			check: func(t *testing.T, w io.Writer) {
				require.True(t, w.(*closerWriter).closed)
			},
		},
		{
			name:    "closer error",
			newW:    func() io.Writer { return &closerWriter{err: errors.New("close boom")} },
			wantErr: "close writer failed",
		},
		{
			name:    "closer panic",
			newW:    func() io.Writer { return &closerWriter{panic: true} },
			wantErr: "panic on close writer",
		},
		{
			name: "flusher ok",
			newW: func() io.Writer { return &flusherWriter{} },
			check: func(t *testing.T, w io.Writer) {
				require.True(t, w.(*flusherWriter).flushed)
			},
		},
		{
			name:    "flusher error",
			newW:    func() io.Writer { return &flusherWriter{err: errors.New("flush boom")} },
			wantErr: "flush writer failed",
		},
		{
			name:  "flusher skipped on force",
			force: true,
			newW:  func() io.Writer { return &flusherWriter{} },
			check: func(t *testing.T, w io.Writer) {
				require.False(t, w.(*flusherWriter).flushed, "force close must not flush")
			},
		},
		{
			name: "flusher without error return",
			newW: func() io.Writer { return &flusherNoErrWriter{} },
			check: func(t *testing.T, w io.Writer) {
				require.True(t, w.(*flusherNoErrWriter).flushed)
			},
		},
		{
			name:  "flusher without error return skipped on force",
			force: true,
			newW:  func() io.Writer { return &flusherNoErrWriter{} },
			check: func(t *testing.T, w io.Writer) {
				require.False(t, w.(*flusherNoErrWriter).flushed)
			},
		},
		{
			name: "plain writer is a no-op",
			newW: func() io.Writer { return &plainWriter{} },
		},
		{
			name: "side closer is delegated",
			newW: func() io.Writer {
				return &sideCloserWriter{sides: []io.Writer{&closerWriter{}}}
			},
			check: func(t *testing.T, w io.Writer) {
				s := w.(*sideCloserWriter)
				require.True(t, s.called)
				require.False(t, s.force)
				require.True(t, s.sides[0].(*closerWriter).closed)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := tt.newW()

			err := closeWriter(w, tt.force)

			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			if tt.check != nil {
				tt.check(t, w)
			}
		})
	}
}

func TestCloseWriters(t *testing.T) {
	tests := []struct {
		name    string
		ws      []io.Writer
		wantErr string
	}{
		{name: "nil slice", ws: nil},
		{
			name:    "aggregates errors and keeps going",
			ws:      []io.Writer{&plainWriter{}, &closerWriter{err: errors.New("boom")}, nil},
			wantErr: "close writer failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := closeWriters(tt.ws, false)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

// ── closeReader ──

func TestCloseReader(t *testing.T) {
	tests := []struct {
		name    string
		force   bool
		newR    func() io.Reader
		wantErr string
		check   func(t *testing.T, r io.Reader)
	}{
		{
			name: "not a closer",
			newR: func() io.Reader { return &plainReader{s: "x"} },
		},
		{
			name: "closer ok",
			newR: func() io.Reader { return &closerReader{} },
			check: func(t *testing.T, r io.Reader) {
				require.True(t, r.(*closerReader).closed)
			},
		},
		{
			name:    "closer error",
			newR:    func() io.Reader { return &closerReader{err: errors.New("close boom")} },
			wantErr: "close reader failed",
		},
		{
			name:    "closer panic",
			newR:    func() io.Reader { return &closerReader{panic: true} },
			wantErr: "panic on close reader",
		},
		{
			name:  "side closer is delegated with force",
			force: true,
			newR:  func() io.Reader { return &sideCloserReader{} },
			check: func(t *testing.T, r io.Reader) {
				s := r.(*sideCloserReader)
				require.True(t, s.called)
				require.True(t, s.force)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := tt.newR()

			err := closeReader(r, tt.force)

			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			if tt.check != nil {
				tt.check(t, r)
			}
		})
	}
}

func TestCloseReaders(t *testing.T) {
	tests := []struct {
		name    string
		rs      []io.Reader
		wantErr string
	}{
		{name: "nil slice", rs: nil},
		{
			name:    "aggregates errors",
			rs:      []io.Reader{&plainReader{s: "x"}, &closerReader{err: errors.New("boom")}, nil},
			wantErr: "close reader failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := closeReaders(tt.rs, false)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

// ── BaseWorker closing ──

// newLayeredWorker builds a worker with r2(r1(src)) / w2(w1(sink)).
func newLayeredWorker(t *testing.T) (*BaseWorker, *orderLog) {
	t.Helper()
	o := &orderLog{}
	wk := &BaseWorker{}
	wk.ReadFromReader(&orderReader{name: "src", log: o}, wrapR("r1", o), wrapR("r2", o))
	wk.WriteToWriter(&orderWriter{name: "sink", log: o}, wrapW("w1", o), wrapW("w2", o))
	require.NoError(t, wk.Init(context.Background()))
	return wk, o
}

func TestBaseWorkerClose(t *testing.T) {
	tests := []struct {
		name      string
		close1    bool // force flag of the first Close
		close2    bool
		wantOrder []string
	}{
		{
			name:   "graceful closes outer first, raw last",
			close1: false,
			wantOrder: []string{
				"r2", "r1", "src", // readers: outer -> raw
				"w2", "w1", "sink", // writers: outer -> raw (flush chain)
			},
		},
		{
			name:   "force closes raw ends first then outer layers",
			close1: true,
			wantOrder: []string{
				"src", "sink", // raw ends first: unblock in-flight IO
				"r1", "r2", "w1", "w2",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wk, order := newLayeredWorker(t)

			require.NoError(t, wk.Close(tt.close1))

			require.Equal(t, tt.wantOrder, order.get())

			// a second Close (either mode) must be a no-op
			require.NoError(t, wk.Close(tt.close2))
			require.Equal(t, tt.wantOrder, order.get(), "second Close must not touch the layers again")
		})
	}
}

func TestBaseWorkerCloseWithoutInit(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(wk *BaseWorker)
	}{
		{name: "nothing wired", prepare: func(*BaseWorker) {}},
		{
			name: "raw reader and writer only",
			prepare: func(wk *BaseWorker) {
				wk.ReadFromReader(&closerReader{})
				wk.WriteToWriter(&closerWriter{})
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wk := &BaseWorker{}
			tt.prepare(wk)

			require.NoError(t, wk.Close(false))
			require.NoError(t, wk.Close(true))
		})
	}
}

func TestBaseWorkerAbort(t *testing.T) {
	wk, order := newLayeredWorker(t)

	wk.abort()

	// abort only touches the raw ends, without flushing outer wrappers
	require.Equal(t, []string{"src", "sink"}, order.get())
}

// ── wrapping / accessors ──

func TestBaseWorkerWrapping(t *testing.T) {
	tests := []struct {
		name         string
		build        func() *BaseWorker
		wantRead     string
		wantWrite    string
		wantReaderWr bool
		wantWriterWr bool
	}{
		{
			name:  "nothing wired",
			build: func() *BaseWorker { return &BaseWorker{} },
		},
		{
			name: "raw only",
			build: func() *BaseWorker {
				return &BaseWorker{r: strings.NewReader("in"), w: &plainWriter{}}
			},
			wantRead:  "in",
			wantWrite: "writer",
		},
		{
			name: "wrapped",
			build: func() *BaseWorker {
				wk := &BaseWorker{}
				wk.ReadFromReader(strings.NewReader("in"), BufRead(4))
				wk.WriteToWriter(&plainWriter{}, BufWrite(4))
				return wk
			},
			wantRead:     "reader",
			wantWrite:    "writer",
			wantReaderWr: true,
			wantWriterWr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wk := tt.build()
			require.NoError(t, wk.Init(context.Background()))

			require.Equal(t, tt.wantReaderWr, wk.ReaderWrapped())
			require.Equal(t, tt.wantWriterWr, wk.WriterWrapped())

			if tt.wantRead == "" {
				require.Nil(t, wk.Reader())
			} else {
				require.NotNil(t, wk.Reader())
			}
			if tt.wantWrite == "" {
				require.Nil(t, wk.Writer())
			} else {
				require.NotNil(t, wk.Writer())
			}
			require.False(t, wk.SupportZeroCopy())
		})
	}
}

func TestBaseWorkerRunPanics(t *testing.T) {
	require.PanicsWithValue(t, "not implemented", func() {
		_ = (&BaseWorker{}).Run(context.Background())
	})
}
