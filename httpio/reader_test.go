package httpio

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/donkeywon/golib/util/httpc"
	"github.com/stretchr/testify/require"
)

// ── test server ──

// serverConfig describes the behaviour of the test object server.
type serverConfig struct {
	content      []byte
	etag         string
	supportRange bool // advertise Accept-Ranges and honour Range
	ignoreRange  bool // advertise Accept-Ranges but always answer 200 from byte 0
	wrongStart   bool // answer 206 but always claim Content-Range starts at 0
	noContentLen bool // omit Content-Length (chunked response)
	failHead     int32
	failGet      int32
	failStatus   int
	onGet        func(*http.Request)
	block        chan struct{} // when set, GET blocks until it is closed
}

type testServer struct {
	*httptest.Server
	cfg serverConfig

	headHits atomic.Int32
	getHits  atomic.Int32
}

func newTestServer(t *testing.T, cfg serverConfig) *testServer {
	t.Helper()
	if cfg.failStatus == 0 {
		cfg.failStatus = http.StatusInternalServerError
	}
	s := &testServer{cfg: cfg}
	s.Server = httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(s.Close)
	return s
}

func (s *testServer) handle(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg

	if cfg.etag != "" {
		w.Header().Set("ETag", cfg.etag)
	}
	if cfg.supportRange || cfg.ignoreRange {
		w.Header().Set("Accept-Ranges", "bytes")
	}
	fullLen := func() {
		if !cfg.noContentLen {
			w.Header().Set("Content-Length", strconv.Itoa(len(cfg.content)))
		}
	}

	switch r.Method {
	case http.MethodHead:
		if s.headHits.Add(1) <= cfg.failHead {
			w.WriteHeader(cfg.failStatus)
			return
		}
		fullLen()
		w.WriteHeader(http.StatusOK)

	case http.MethodGet:
		if cfg.onGet != nil {
			cfg.onGet(r)
		}
		if s.getHits.Add(1) <= cfg.failGet {
			w.WriteHeader(cfg.failStatus)
			return
		}
		if cfg.block != nil {
			<-cfg.block
		}
		if !cfg.supportRange || cfg.ignoreRange {
			fullLen()
			w.WriteHeader(http.StatusOK) // ignores Range: always answers from byte 0
			_, _ = w.Write(cfg.content)
			return
		}

		var from, to int
		_, _ = fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &from, &to)
		if from >= len(cfg.content) {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if to >= len(cfg.content) {
			to = len(cfg.content) - 1
		}
		start := from
		if cfg.wrongStart {
			start = 0
			to = len(cfg.content) - 1
		}
		chunk := cfg.content[start : to+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, to, len(cfg.content)))
		w.Header().Set("Content-Length", strconv.Itoa(len(chunk)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(chunk)

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *testServer) reader(t *testing.T, opts ...Option) *Reader {
	t.Helper()
	return NewReader(context.Background(), s.URL, append([]Option{WithClient(s.Client())}, opts...)...)
}

// blob is the default object used by most cases.
var blob = []byte("0123456789")

// ── helpers ──

type sinkFunc func([]byte) (int, error)

func (f sinkFunc) Write(p []byte) (int, error) { return f(p) }

// errReader fails every Read call.
type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

// failOnReadBody is a response body whose Read fails.
type failOnReadBody struct{ err error }

func (f failOnReadBody) Read([]byte) (int, error) { return 0, f.err }
func (f failOnReadBody) Close() error             { return nil }

// trackingBody records whether Close was called.
type trackingBody struct {
	r      *bytes.Reader
	closed bool
}

func (b *trackingBody) Read(p []byte) (int, error) { return b.r.Read(p) }
func (b *trackingBody) Close() error               { b.closed = true; return nil }

// ── options ──

func TestOptions(t *testing.T) {
	tests := []struct {
		name    string
		opt     func() Option
		want    option
		panics  string
		prepare func(o *option)
	}{
		{
			name: "offset applied",
			opt:  func() Option { return Offset(5) },
			want: option{retry: 1, offset: 5},
		},
		{
			name:   "negative offset panics",
			opt:    func() Option { return Offset(-1) },
			panics: "negative offset",
		},
		{
			name: "limit applied",
			opt:  func() Option { return Limit(7) },
			want: option{retry: 1, limit: 7},
		},
		{
			name:   "negative limit panics",
			opt:    func() Option { return Limit(-1) },
			panics: "negative limit",
		},
		{
			name: "retry applied",
			opt:  func() Option { return Retry(3) },
			want: option{retry: 3},
		},
		{
			name: "zero retry keeps default",
			opt:  func() Option { return Retry(0) },
			want: option{retry: 1},
		},
		{
			name:   "negative retry panics",
			opt:    func() Option { return Retry(-1) },
			panics: "negative retry",
		},
		{
			name: "nil client ignored",
			opt:  func() Option { return WithClient(nil) },
			want: option{retry: 1},
		},
		{
			name: "response header timeout applied",
			opt:  func() Option { return WithResponseHeaderTimeout(time.Second) },
			want: option{retry: 1, responseHeaderTimeout: time.Second},
		},
		{
			name: "non positive response header timeout ignored",
			opt:  func() Option { return WithResponseHeaderTimeout(0) },
			want: option{retry: 1},
		},
		{
			name: "http options appended",
			opt: func() Option {
				return WithHTTPOptions(httpc.WithHeaders("k", "v"), httpc.WithHeaders("k2", "v2"))
			},
			want: option{retry: 1},
			prepare: func(o *option) {
				require.Len(t, o.httpOptions, 2)
				o.httpOptions = nil
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := newOption()
			if tt.panics != "" {
				require.PanicsWithValue(t, tt.panics, func() { tt.opt() })
				return
			}

			tt.opt()(o)
			if tt.prepare != nil {
				tt.prepare(o)
			}
			require.Equal(t, tt.want, *o)
		})
	}
}

// ── construction ──

func TestNewReader(t *testing.T) {
	tests := []struct {
		name  string
		run   func(t *testing.T)
		setup func() []Option
	}{
		{
			name: "nil context panics",
			run: func(t *testing.T) {
				require.PanicsWithValue(t, "nil context", func() {
					//nolint:nilcontext // intentional: verifies the panic
					NewReader(nil, "http://example.com")
				})
			},
		},
		{
			name: "default client closes idle connections on close",
			run: func(t *testing.T) {
				s := newTestServer(t, serverConfig{content: blob, supportRange: true})
				r := NewReader(context.Background(), s.URL)

				require.False(t, r.withClient)
				_, err := r.Read(make([]byte, 2))
				require.NoError(t, err)
				require.NoError(t, r.Close())
			},
		},
		{
			name:  "response header timeout applied to default transport",
			setup: func() []Option { return []Option{WithResponseHeaderTimeout(time.Minute)} },
			run: func(t *testing.T) {
				r := NewReader(context.Background(), "http://example.com", WithResponseHeaderTimeout(time.Minute))
				tr, ok := r.c.Transport.(*http.Transport)
				require.True(t, ok)
				require.Equal(t, time.Minute, tr.ResponseHeaderTimeout)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { tt.run(t) })
	}
}

// ── Read ──

func TestRead(t *testing.T) {
	tests := []struct {
		name  string
		cfg   serverConfig
		opts  []Option
		ctx   func() (context.Context, context.CancelFunc)
		p     []byte
		want  string
		errIs error
		errTx string
		calls int
	}{
		{
			name: "range full content",
			cfg:  serverConfig{content: blob, etag: "v1", supportRange: true},
			p:    make([]byte, 10),
			want: string(blob),
		},
		{
			name: "range with offset",
			cfg:  serverConfig{content: blob, supportRange: true},
			opts: []Option{Offset(5)},
			p:    make([]byte, 5),
			want: "56789",
		},
		{
			name: "range with limit",
			cfg:  serverConfig{content: blob, supportRange: true},
			opts: []Option{Limit(4)},
			p:    make([]byte, 10),
			want: "0123",
		},
		{
			name: "range with offset and limit",
			cfg:  serverConfig{content: blob, supportRange: true},
			opts: []Option{Offset(2), Limit(3)},
			p:    make([]byte, 10),
			want: "234",
		},
		{
			name: "limit beyond eof is clamped",
			cfg:  serverConfig{content: blob, supportRange: true},
			opts: []Option{Limit(100)},
			p:    make([]byte, 100),
			want: string(blob),
		},
		{
			name: "no range fallback",
			cfg:  serverConfig{content: blob},
			p:    make([]byte, 10),
			want: string(blob),
		},
		{
			name:  "no range with offset is rejected",
			cfg:   serverConfig{content: blob},
			opts:  []Option{Offset(2)},
			p:     make([]byte, 3),
			errIs: ErrRangeUnsupported,
		},
		{
			name: "no range with limit truncates",
			cfg:  serverConfig{content: blob},
			opts: []Option{Limit(4)},
			p:    make([]byte, 10),
			want: "0123",
		},
		{
			name: "empty object",
			cfg:  serverConfig{content: nil, supportRange: true},
			p:    make([]byte, 4),
			want: "",
		},
		{
			name: "canceled context",
			cfg:  serverConfig{content: blob, supportRange: true},
			ctx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, cancel
			},
			p:     make([]byte, 4),
			errIs: context.Canceled,
		},
		{
			name:  "head failure",
			cfg:   serverConfig{content: blob, supportRange: true, failHead: 5},
			opts:  []Option{Retry(2)},
			p:     make([]byte, 4),
			errTx: "head failed",
		},
		{
			name:  "no range get failure",
			cfg:   serverConfig{content: blob, failGet: 5},
			opts:  []Option{Retry(2)},
			p:     make([]byte, 4),
			errTx: "unexpected response status code",
		},
		{
			name:  "server ignores range for offset",
			cfg:   serverConfig{content: blob, ignoreRange: true},
			opts:  []Option{Offset(5)},
			p:     make([]byte, 5),
			errTx: "unexpected response status code",
		},
		{
			name:  "range with wrong start",
			cfg:   serverConfig{content: blob, supportRange: true, wrongStart: true},
			opts:  []Option{Offset(5)},
			p:     make([]byte, 5),
			errIs: ErrUnexpectedRange,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestServer(t, tt.cfg)

			var r *Reader
			if tt.ctx != nil {
				ctx, cancel := tt.ctx()
				defer cancel()
				r = NewReader(ctx, s.URL, append([]Option{WithClient(s.Client())}, tt.opts...)...)
			} else {
				r = s.reader(t, tt.opts...)
			}
			defer func() { _ = r.Close() }()

			got, err := io.ReadAll(r)

			switch {
			case tt.errIs != nil:
				require.ErrorIs(t, err, tt.errIs)
			case tt.errTx != "":
				require.ErrorContains(t, err, tt.errTx)
			default:
				require.NoError(t, err)
			}
			require.Equal(t, tt.want, string(got))
		})
	}
}

// TestRead_ExhaustedNoRange covers the "limit reached" shortcut of the no-range path.
func TestRead_ExhaustedNoRange(t *testing.T) {
	s := newTestServer(t, serverConfig{content: blob}) // no Accept-Ranges → no-range path

	r := s.reader(t, Limit(4))
	p := make([]byte, 10)

	n, err := r.Read(p)
	require.NoError(t, err)
	require.Equal(t, "0123", string(p[:n]))

	n, err = r.Read(p)
	require.Zero(t, n)
	require.ErrorIs(t, err, io.EOF)
}

// TestRead_NoRangeLimitExhaustedWithOpenBody covers the defensive close of
// readNoRange when the limit is already consumed but the body is still open
// (state-injection, the public flow closes the body at the exact-limit read).
func TestRead_NoRangeLimitExhaustedWithOpenBody(t *testing.T) {
	s := newTestServer(t, serverConfig{content: blob}) // no Accept-Ranges → no-range path

	r := s.reader(t, Limit(4))
	require.NoError(t, r.initOnce())

	body := &trackingBody{r: bytes.NewReader(blob)}
	r.mu.Lock()
	r.respBody = body
	atomic.StoreInt64(&r.offset, 4) // 已消费到 limit 末尾
	r.mu.Unlock()

	p := make([]byte, 4)
	n, err := r.Read(p)
	require.Zero(t, n)
	require.ErrorIs(t, err, io.EOF)
	require.True(t, body.closed, "越界返回前必须关闭仍打开的 body")

	// EOF 粘性: 后续 Read 直接返回
	n, err = r.Read(p)
	require.Zero(t, n)
	require.ErrorIs(t, err, io.EOF)
}

// TestRead_NoRangeBodyErrorSticky ensures a body error is reported once and kept.
func TestRead_NoRangeBodyErrorSticky(t *testing.T) {
	bodyErr := errors.New("body broken")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(blob)
	}))
	defer srv.Close()

	r := NewReader(context.Background(), srv.URL, WithClient(srv.Client()))
	require.NoError(t, r.initOnce())
	require.False(t, r.supportRange)

	r.mu.Lock()
	r.respBody = failOnReadBody{err: bodyErr}
	r.mu.Unlock()

	_, err := r.Read(make([]byte, 4))
	require.ErrorIs(t, err, bodyErr)

	// the error is sticky
	_, err = r.Read(make([]byte, 4))
	require.ErrorIs(t, err, bodyErr)
}

// ── ReadAt ──

func TestReadAt(t *testing.T) {
	tests := []struct {
		name   string
		cfg    serverConfig
		opts   []Option
		ctxOK  bool
		offset int64
		size   int
		want   string
		errIs  error
		errTx  string
	}{
		{
			name:   "reads from offset",
			cfg:    serverConfig{content: blob, supportRange: true},
			offset: 4,
			size:   3,
			want:   "456",
		},
		{
			name:   "empty buffer",
			cfg:    serverConfig{content: blob, supportRange: true},
			offset: 0,
			size:   0,
			want:   "",
		},
		{
			name:   "negative offset",
			cfg:    serverConfig{content: blob, supportRange: true},
			offset: -1,
			size:   2,
			errTx:  "negative offset",
		},
		{
			name:   "offset at end",
			cfg:    serverConfig{content: blob, supportRange: true},
			offset: 10,
			size:   2,
			errIs:  io.EOF,
		},
		{
			name:   "no range support",
			cfg:    serverConfig{content: blob},
			offset: 0,
			size:   2,
			errIs:  ErrRangeUnsupported,
		},
		{
			name:   "short response returns eof",
			cfg:    serverConfig{content: blob, supportRange: true},
			offset: 8,
			size:   8,
			want:   "89",
			errIs:  io.EOF,
		},
		{
			name:   "wrong range start",
			cfg:    serverConfig{content: blob, supportRange: true, wrongStart: true},
			offset: 4,
			size:   2,
			errIs:  ErrUnexpectedRange,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestServer(t, tt.cfg)
			r := s.reader(t, tt.opts...)
			defer func() { _ = r.Close() }()

			p := make([]byte, tt.size)
			n, err := r.ReadAt(p, tt.offset)

			switch {
			case tt.errIs != nil:
				require.ErrorIs(t, err, tt.errIs)
			case tt.errTx != "":
				require.ErrorContains(t, err, tt.errTx)
			default:
				require.NoError(t, err)
			}
			require.Equal(t, tt.want, string(p[:n]))
		})
	}
}

func TestReadAt_CanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := NewReader(ctx, "http://example.com")
	defer cancel()

	_, err := r.ReadAt(make([]byte, 4), 0)
	require.ErrorIs(t, err, context.Canceled)
}

func TestReadAt_InitError(t *testing.T) {
	s := newTestServer(t, serverConfig{content: blob, supportRange: true, failHead: 5})
	r := s.reader(t, Retry(1))
	defer func() { _ = r.Close() }()

	_, err := r.ReadAt(make([]byte, 4), 0)
	require.ErrorContains(t, err, "head failed")
}

// ── WriteTo ──

func TestWriteTo(t *testing.T) {
	tests := []struct {
		name  string
		cfg   serverConfig
		opts  []Option
		want  string
		errIs error
		errTx string
	}{
		{
			name: "range path",
			cfg:  serverConfig{content: blob, supportRange: true},
			want: string(blob),
		},
		{
			name: "range with offset",
			cfg:  serverConfig{content: blob, supportRange: true},
			opts: []Option{Offset(6)},
			want: "6789",
		},
		{
			name: "range with limit",
			cfg:  serverConfig{content: blob, supportRange: true},
			opts: []Option{Limit(3)},
			want: "012",
		},
		{
			name: "no range path",
			cfg:  serverConfig{content: blob},
			want: string(blob),
		},
		{
			name: "no range with limit",
			cfg:  serverConfig{content: blob},
			opts: []Option{Limit(4)},
			want: "0123",
		},
		{
			name: "no range with limit beyond eof",
			cfg:  serverConfig{content: blob},
			opts: []Option{Limit(100)},
			want: string(blob),
		},
		{
			name: "no range with offset rejected",
			cfg:  serverConfig{content: blob},
			opts: []Option{Offset(1)},
			// offset>0 with no range support is refused before any request
			errIs: ErrRangeUnsupported,
		},
		{
			name: "no range retries the setup",
			cfg:  serverConfig{content: blob, failGet: 1},
			opts: []Option{Retry(3)},
			want: string(blob),
		},
		{
			name:  "no range exhausted",
			cfg:   serverConfig{content: blob, failGet: 5},
			opts:  []Option{Retry(2)},
			errTx: "unexpected response status code",
		},
		{
			name:  "range path failure",
			cfg:   serverConfig{content: blob, supportRange: true, failGet: 5},
			opts:  []Option{Retry(2)},
			errTx: "unexpected response status code",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestServer(t, tt.cfg)
			r := s.reader(t, tt.opts...)
			defer func() { _ = r.Close() }()

			var buf bytes.Buffer
			n, err := r.WriteTo(&buf)

			switch {
			case tt.errIs != nil:
				require.ErrorIs(t, err, tt.errIs)
			case tt.errTx != "":
				require.ErrorContains(t, err, tt.errTx)
			default:
				require.NoError(t, err)
			}
			require.Equal(t, tt.want, buf.String())
			require.EqualValues(t, len(buf.String()), n)
		})
	}
}

func TestWriteTo_CanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := NewReader(ctx, "http://example.com")
	defer cancel()

	_, err := r.WriteTo(io.Discard)
	require.ErrorIs(t, err, context.Canceled)
}

func TestWriteTo_InitError(t *testing.T) {
	s := newTestServer(t, serverConfig{content: blob, supportRange: true, failHead: 5})
	r := s.reader(t, Retry(1))
	defer func() { _ = r.Close() }()

	_, err := r.WriteTo(io.Discard)
	require.ErrorContains(t, err, "head failed")
}

func TestWriteTo_WriterError(t *testing.T) {
	tests := []struct {
		name    string
		opts    []Option
		wantGet int32
	}{
		{name: "no retry", wantGet: 1},
		{name: "broken sink is not retried", opts: []Option{Retry(3)}, wantGet: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestServer(t, serverConfig{content: blob, supportRange: true})
			r := s.reader(t, tt.opts...)
			defer func() { _ = r.Close() }()

			writeErr := errors.New("sink broken")
			n, err := r.WriteTo(sinkFunc(func([]byte) (int, error) { return 0, writeErr }))

			require.ErrorIs(t, err, writeErr)
			require.Zero(t, n)
			require.EqualValues(t, tt.wantGet, s.getHits.Load(), "a broken sink must not trigger another range request")
		})
	}
}

func TestWriteError(t *testing.T) {
	inner := errors.New("disk full")
	we := writeError{err: inner}

	require.EqualError(t, we, inner.Error())
	require.ErrorIs(t, we, inner)
	require.False(t, retryable(we), "a destination write error must not be retried")
	require.False(t, retryable(fmt.Errorf("wrapped: %w", we)))
}

func TestReadErrTracker(t *testing.T) {
	readErr := errors.New("connection reset")

	tests := []struct {
		name        string
		r           io.Reader
		wantTracked error
		probe       error
		wantIsRead  bool
	}{
		{name: "plain eof is not tracked", r: strings.NewReader(""), probe: io.EOF},
		{name: "source failure is tracked", r: errReader{err: readErr}, wantTracked: readErr, probe: readErr, wantIsRead: true},
		{
			name:        "wrapped source failure is still a read error",
			r:           errReader{err: readErr},
			wantTracked: readErr,
			probe:       fmt.Errorf("copy: %w", readErr),
			wantIsRead:  true,
		},
		{
			name:        "a different error is not a read error",
			r:           errReader{err: readErr},
			wantTracked: readErr,
			probe:       errors.New("disk full"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tracker := &readErrTracker{r: tt.r}
			_, err := tracker.Read(make([]byte, 8))
			require.Error(t, err, "every case reads until an error")

			if tt.wantTracked == nil {
				require.NoError(t, tracker.err)
			} else {
				require.ErrorIs(t, tracker.err, tt.wantTracked)
			}
			require.Equal(t, tt.wantIsRead, tracker.isReadErr(tt.probe))
		})
	}
}

func TestRead_EOFReleasesBody(t *testing.T) {
	s := newTestServer(t, serverConfig{content: blob, supportRange: true})
	r := s.reader(t)
	defer func() { _ = r.Close() }()

	got, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Equal(t, blob, got)
	require.Nil(t, r.respBody, "the response body must be released once the range is drained")

	_, err = r.Read(make([]byte, 4))
	require.ErrorIs(t, err, io.EOF)
	require.EqualValues(t, 1, s.getHits.Load(), "a drained reader must not issue another request")
}

// ── Close ──

func TestClose(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T, s *testServer)
	}{
		{
			name: "before any read",
			run: func(t *testing.T, s *testServer) {
				r := s.reader(t)
				require.NoError(t, r.Close())
			},
		},
		{
			name: "after a read closes the body",
			run: func(t *testing.T, s *testServer) {
				r := s.reader(t)
				_, err := r.Read(make([]byte, 2))
				require.NoError(t, err)
				require.NoError(t, r.Close())
			},
		},
		{
			name: "twice is a no-op",
			run: func(t *testing.T, s *testServer) {
				r := s.reader(t)
				require.NoError(t, r.Close())
				require.NoError(t, r.Close())
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestServer(t, serverConfig{content: blob, supportRange: true})
			tt.run(t, s)
		})
	}
}

func TestClose_UnblocksRead(t *testing.T) {
	release := make(chan struct{})
	s := newTestServer(t, serverConfig{content: blob, supportRange: true, block: release})
	defer close(release)

	r := s.reader(t)

	done := make(chan error, 1)
	go func() { _, err := r.Read(make([]byte, 4)); done <- err }()

	time.Sleep(50 * time.Millisecond)
	require.NoError(t, r.Close())

	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("read was not unblocked by Close")
	}
}

// ── Len / Size / Offset ──

func TestLenSizeOffset(t *testing.T) {
	tests := []struct {
		name       string
		cfg        serverConfig
		opts       []Option
		readN      int
		allowEOF   bool
		wantSize   int64
		wantLen    int64
		wantOffset int64
	}{
		{
			name:       "unknown before head",
			cfg:        serverConfig{content: blob, supportRange: true},
			readN:      -1, // do not read
			wantSize:   -1,
			wantLen:    -1,
			wantOffset: 0,
		},
		{
			name:       "full object",
			cfg:        serverConfig{content: blob, supportRange: true},
			readN:      2,
			wantSize:   10,
			wantLen:    8,
			wantOffset: 2,
		},
		{
			name:       "with offset",
			cfg:        serverConfig{content: blob, supportRange: true},
			opts:       []Option{Offset(4)},
			readN:      2,
			wantSize:   6,
			wantLen:    4,
			wantOffset: 6,
		},
		{
			name:       "with limit",
			cfg:        serverConfig{content: blob, supportRange: true},
			opts:       []Option{Limit(3)},
			readN:      1,
			wantSize:   3,
			wantLen:    2,
			wantOffset: 1,
		},
		{
			name:       "limit beyond eof is clamped",
			cfg:        serverConfig{content: blob, supportRange: true},
			opts:       []Option{Limit(100)},
			readN:      1,
			wantSize:   10,
			wantLen:    9,
			wantOffset: 1,
		},
		{
			name:       "empty object",
			cfg:        serverConfig{content: nil, supportRange: true},
			readN:      1,
			allowEOF:   true,
			wantSize:   0,
			wantLen:    0,
			wantOffset: 0,
		},
		{
			name:       "no range support still reports size",
			cfg:        serverConfig{content: blob},
			readN:      1,
			wantSize:   10,
			wantLen:    9,
			wantOffset: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestServer(t, tt.cfg)
			r := s.reader(t, tt.opts...)
			defer func() { _ = r.Close() }()

			if tt.readN >= 0 {
				_, err := r.Read(make([]byte, max(tt.readN, 1)))
				if tt.allowEOF {
					require.ErrorIs(t, err, io.EOF)
				} else {
					require.NoError(t, err)
				}
			}

			require.Equal(t, tt.wantSize, r.Size(), "Size")
			require.Equal(t, tt.wantLen, r.Len(), "Len")
			require.Equal(t, tt.wantOffset, r.Offset(), "Offset")
		})
	}
}

// ── content range helpers ──

func TestParseContentRangeStart(t *testing.T) {
	tests := []struct {
		in    string
		want  int64
		wantK bool
	}{
		{"bytes 5-9/10", 5, true},
		{"bytes 0-0/1", 0, true},
		{"5-9/10", 0, false},
		{"bytes 9/10", 0, false},
		{"bytes -9/10", 0, false},
		{"bytes x-9/10", 0, false},
		{"", 0, false},
	}

	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, ok := parseContentRangeStart(tt.in)
			require.Equal(t, tt.wantK, ok)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestCheckRangeStart(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		header  string
		offset  int64
		wantErr bool
	}{
		{name: "full response passes", status: http.StatusOK, offset: 5},
		{name: "matching range passes", status: http.StatusPartialContent, header: "bytes 5-9/10", offset: 5},
		{name: "missing header passes", status: http.StatusPartialContent, offset: 5},
		{name: "mismatched range fails", status: http.StatusPartialContent, header: "bytes 0-9/10", offset: 5, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := &http.Response{StatusCode: tt.status, Header: http.Header{}}
			if tt.header != "" {
				resp.Header.Set("Content-Range", tt.header)
			}

			err := checkRangeStart(tt.offset)(resp)

			if tt.wantErr {
				require.ErrorIs(t, err, ErrUnexpectedRange)
				return
			}
			require.NoError(t, err)
		})
	}
}

// ── retry classification ──

func TestRetryable(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"object changed", ErrObjectChanged, false},
		{"wrapped object changed", fmt.Errorf("x: %w", ErrObjectChanged), false},
		{"unexpected range", ErrUnexpectedRange, false},
		{"server error", httpc.StatusCodeError(http.StatusInternalServerError), true},
		{"request timeout", httpc.StatusCodeError(http.StatusRequestTimeout), true},
		{"too many requests", httpc.StatusCodeError(http.StatusTooManyRequests), true},
		{"not found", httpc.StatusCodeError(http.StatusNotFound), false},
		{"generic", errors.New("boom"), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, retryable(tt.err))
			if tt.err != nil {
				require.Equal(t, tt.want, retryableWithoutEOF(tt.err))
			}
		})
	}

	require.False(t, retryableWithoutEOF(io.EOF))
}

// ── retry behaviour ──

func TestRetry(t *testing.T) {
	tests := []struct {
		name  string
		cfg   serverConfig
		opts  []Option
		read  bool
		want  string
		errTx string
	}{
		{
			name: "head retried",
			cfg:  serverConfig{content: blob, supportRange: true, failHead: 1},
			opts: []Option{Retry(3)},
			read: true,
			want: string(blob),
		},
		{
			name: "get retried",
			cfg:  serverConfig{content: blob, supportRange: true, failGet: 1},
			opts: []Option{Retry(3)},
			read: true,
			want: string(blob),
		},
		{
			name:  "get exhausted",
			cfg:   serverConfig{content: blob, supportRange: true, failGet: 5},
			opts:  []Option{Retry(2)},
			read:  true,
			errTx: "unexpected response status code",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestServer(t, tt.cfg)
			r := s.reader(t, tt.opts...)
			defer func() { _ = r.Close() }()

			got, err := io.ReadAll(r)

			if tt.errTx != "" {
				require.ErrorContains(t, err, tt.errTx)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, string(got))
		})
	}
}

// ── regression: limit / range / etag ordering ──

func TestRead_LimitBeyondEOFEndsCleanly(t *testing.T) {
	s := newTestServer(t, serverConfig{content: blob, etag: "v1", supportRange: true})
	r := s.reader(t, Limit(100))
	defer func() { _ = r.Close() }()

	got, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Equal(t, blob, got)
	require.EqualValues(t, len(blob), r.Size())

	n, err := r.WriteTo(io.Discard)
	require.NoError(t, err, "must not turn into an out-of-range request")
	require.Zero(t, n)
}

func TestReadAt_ETagCheckedBeforeBodyRead(t *testing.T) {
	var etag atomic.Value
	etag.Store("v1")
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", etag.Load().(string))
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.Itoa(len(blob)))
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}

		var from, to int
		_, _ = fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &from, &to)
		if to >= len(blob) {
			to = len(blob) - 1
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, len(blob)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(blob[from : to+1])
	}))
	defer s.Close()

	r := NewReader(context.Background(), s.URL, WithClient(s.Client()))
	defer func() { _ = r.Close() }()

	_, err := r.Read(make([]byte, 2))
	require.NoError(t, err)

	etag.Store("v2")
	p := make([]byte, 8)

	n, err := r.ReadAt(p, 2)

	require.ErrorIs(t, err, ErrObjectChanged)
	require.Zero(t, n)
	require.Equal(t, make([]byte, 8), p, "buffer must stay untouched")
}

// TestConcurrentReadAt exercises several readers of the same object in parallel.
func TestConcurrentReadAt(t *testing.T) {
	s := newTestServer(t, serverConfig{content: blob, supportRange: true})
	r := s.reader(t)
	defer func() { _ = r.Close() }()

	const workers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			p := make([]byte, 2) // offsets 0..7 keep every read inside the object
			n, err := r.ReadAt(p, int64(i))
			if err == nil && string(p[:n]) != string(blob[i:i+n]) {
				err = fmt.Errorf("worker %d got %q", i, p[:n])
			}
			errCh <- err
		}(i)
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		require.NoError(t, err)
	}
}

// keep imports used even if some table shrinks during maintenance
var _ = strings.TrimSpace

func TestRead_EmptyBuffer(t *testing.T) {
	s := newTestServer(t, serverConfig{content: blob, supportRange: true})
	r := s.reader(t)
	defer func() { _ = r.Close() }()

	n, err := r.Read(nil)

	require.NoError(t, err)
	require.Zero(t, n)
}

// TestRead_RangeBodyError covers the body read failure of the range path.
func TestRead_RangeBodyError(t *testing.T) {
	bodyErr := errors.New("body broken")
	s := newTestServer(t, serverConfig{content: blob, supportRange: true})
	r := s.reader(t)
	defer func() { _ = r.Close() }()
	require.NoError(t, r.initOnce())

	r.mu.Lock()
	r.respBody = failOnReadBody{err: bodyErr}
	r.mu.Unlock()

	_, err := r.Read(make([]byte, 4))
	require.ErrorIs(t, err, bodyErr)

	r.mu.Lock()
	require.Nil(t, r.respBody, "the failed body must be released and reset")
	r.mu.Unlock()
}
