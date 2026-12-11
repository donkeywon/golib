package workers

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// plainWriterT 只实现 io.Writer, 不含 ReaderFrom, 用于隔离 hasDirectCopy 判定。
type plainWriterT struct{ buf bytes.Buffer }

func (w *plainWriterT) Write(p []byte) (int, error) { return w.buf.Write(p) }

// plainReaderT 只实现 io.Reader, 不含 WriterTo, 用于走 CopyBuffer 分支。
type plainReaderT struct{ data string }

func (r *plainReaderT) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// writerToReader 实现 io.WriterTo, 覆盖 hasDirectCopy 的 reader 分支。
type writerToReader struct{ data string }

func (r *writerToReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func (r *writerToReader) WriteTo(w io.Writer) (int64, error) {
	n, err := w.Write([]byte(r.data))
	return int64(n), err
}

// readerFromWriter 实现 io.ReaderFrom, 覆盖 hasDirectCopy 的 writer 分支。
type readerFromWriter struct{ buf bytes.Buffer }

func (w *readerFromWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }
func (w *readerFromWriter) ReadFrom(r io.Reader) (int64, error) {
	return io.Copy(&w.buf, r)
}

func TestNewCopy(t *testing.T) {
	c := NewCopy(0)
	require.NotNil(t, c)
	assert.Zero(t, c.bufSize)
}

func TestHasDirectCopy(t *testing.T) {
	tests := []struct {
		name string
		r    io.Reader
		w    io.Writer
		want bool
	}{
		{"neither", errReader{err: io.EOF}, &plainWriterT{}, false},
		{"writer to reader", &writerToReader{data: "x"}, &plainWriterT{}, true},
		{"reader from writer", errReader{err: io.EOF}, &readerFromWriter{}, true},
		{"both", &writerToReader{data: "x"}, &readerFromWriter{}, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, hasDirectCopy(tc.r, tc.w))
		})
	}
}

func TestCopyRun(t *testing.T) {
	var typedNilW *bytes.Buffer

	tests := []struct {
		name    string
		c       *Copy
		ctx     func() context.Context
		r       io.Reader
		w       io.Writer
		wantOut string
		check   func(t *testing.T, w io.Writer)
		wantErr string
	}{
		{
			name:    "nil reader",
			r:       nil,
			w:       &bytes.Buffer{},
			wantErr: "copy worker requires both reader and writer",
		},
		{
			name:    "typed nil reader",
			r:       (*writerToReader)(nil),
			w:       &bytes.Buffer{},
			wantErr: "copy worker requires both reader and writer",
		},
		{
			name:    "nil writer",
			r:       strings.NewReader("x"),
			w:       nil,
			wantErr: "copy worker requires both reader and writer",
		},
		{
			name:    "typed nil writer",
			r:       strings.NewReader("x"),
			w:       typedNilW,
			wantErr: "copy worker requires both reader and writer",
		},
		{
			name: "pre-canceled ctx",
			ctx: func() context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
			r:       strings.NewReader("x"),
			w:       &bytes.Buffer{},
			wantErr: "copy canceled",
		},
		{
			name:    "zero buf size uses io.Copy",
			c:       NewCopy(0),
			r:       strings.NewReader("abc"),
			w:       &bytes.Buffer{},
			wantOut: "abc",
		},
		{
			name:    "writer to reader direct copy",
			c:       NewCopy(4096),
			r:       &writerToReader{data: "direct"},
			w:       &bytes.Buffer{},
			wantOut: "direct",
		},
		{
			name:    "reader from writer direct copy",
			c:       NewCopy(4096),
			r:       strings.NewReader("readfrom"),
			w:       &readerFromWriter{},
			wantOut: "readfrom",
		},
		{
			name: "buffered copy",
			c:    NewCopy(4),
			r:    &plainReaderT{data: "buffered"},
			w:    &plainWriterT{},
			check: func(t *testing.T, w io.Writer) {
				assert.Equal(t, "buffered", w.(*plainWriterT).buf.String())
			},
		},
		{
			name:    "read error is wrapped as copy failed",
			c:       NewCopy(8),
			r:       errReader{err: errBoom},
			w:       &bytes.Buffer{},
			wantErr: "copy failed",
		},
		{
			name: "read error with canceled ctx is copy canceled",
			ctx: func() context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
			c:       NewCopy(8),
			r:       errReader{err: errBoom},
			w:       &bytes.Buffer{},
			wantErr: "copy canceled",
		},
		{
			name: "deadline exceeded is copy canceled",
			ctx: func() context.Context {
				ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
				defer cancel()
				return ctx
			},
			c:       NewCopy(8),
			r:       errReader{err: errBoom},
			w:       &bytes.Buffer{},
			wantErr: "copy canceled",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if tc.ctx != nil {
				ctx = tc.ctx()
			}
			var out bytes.Buffer
			if tc.wantOut != "" {
				tc.w = &out
			}

			err := tc.c.Run(ctx, tc.r, tc.w)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			if tc.wantOut != "" {
				assert.Equal(t, tc.wantOut, out.String())
			}
			if tc.check != nil {
				tc.check(t, tc.w)
			}
		})
	}
}
