package aio

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

var errTestFail = errors.New("test fail")

// ── sinks ──

// failWriter always fails.
type failWriter struct{}

func (f *failWriter) Write(p []byte) (int, error) { return 0, errTestFail }

// shortWriter reports success with one byte less than written.
type shortWriter struct{}

func (s *shortWriter) Write(p []byte) (int, error) { return len(p) - 1, nil }

// blockingWriter blocks on the first Write until release is closed.
type blockingWriter struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func newBlockingWriter() *blockingWriter {
	return &blockingWriter{started: make(chan struct{}), release: make(chan struct{})}
}

func (b *blockingWriter) Write(p []byte) (int, error) {
	b.once.Do(func() {
		close(b.started)
		<-b.release
	})
	return len(p), nil
}

// recordingSink collects everything written to it.
type recordingSink struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *recordingSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *recordingSink) bytes() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.b.Bytes()...)
}

// discard is a sink for cases where the output content is irrelevant.
type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

// ── helpers ──

// forceStop tears a writer down without going through Close, for tests that
// already closed closedCh themselves (Close would double-close it).
func forceStop(w *AsyncWriter) {
	select {
	case <-w.closedCh:
	default:
		close(w.closedCh)
	}

	w.mu.Lock()
	started := w.started
	w.mu.Unlock()

	if started {
		close(w.queue)
		<-w.asyncWriteDone
	}
}

// ── Write ──

func TestAsyncWriter_Write(t *testing.T) {
	tests := []struct {
		name    string
		opts    []Option
		prep    func(w *AsyncWriter)
		p       []byte
		wantN   int
		wantErr error
	}{
		{
			name:    "empty payload is a no-op",
			opts:    []Option{BufSize(8)},
			p:       nil,
			wantN:   0,
			wantErr: nil,
		},
		{
			name:    "partial block stays in buffer",
			opts:    []Option{BufSize(8)},
			p:       []byte("abc"),
			wantN:   3,
			wantErr: nil,
		},
		{
			name:    "exactly one block is enqueued",
			opts:    []Option{BufSize(4)},
			p:       []byte("abcd"),
			wantN:   4,
			wantErr: nil,
		},
		{
			name:    "payload spanning several blocks",
			opts:    []Option{BufSize(4), QueueSize(4)},
			p:       []byte("0123456789abcdef"),
			wantN:   16,
			wantErr: nil,
		},
		{
			name:    "full block resets deadline timer",
			opts:    []Option{BufSize(4), Deadline(time.Minute)},
			p:       []byte("abcd"),
			wantN:   4,
			wantErr: nil,
		},
		{
			name:    "returns recorded async error",
			opts:    []Option{BufSize(8)},
			prep:    func(w *AsyncWriter) { w.asyncWriteErr.Add(errTestFail) },
			p:       []byte("abc"),
			wantN:   0,
			wantErr: errTestFail,
		},
		{
			name:    "closed writer rejects write",
			opts:    []Option{BufSize(8)},
			prep:    func(w *AsyncWriter) { close(w.closedCh) },
			p:       []byte("abc"),
			wantN:   0,
			wantErr: io.ErrClosedPipe,
		},
		{
			name:    "closed writer rejects empty write",
			opts:    []Option{BufSize(8)},
			prep:    func(w *AsyncWriter) { close(w.closedCh) },
			p:       nil,
			wantN:   0,
			wantErr: io.ErrClosedPipe,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := NewAsyncWriter(discard{}, tt.opts...)
			if tt.prep != nil {
				tt.prep(w)
			}

			n, err := w.Write(tt.p)

			require.Equal(t, tt.wantN, n)
			if tt.wantErr == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tt.wantErr)
			}
			forceStop(w)
		})
	}
}

// TestAsyncWriter_WriteBlocksThenClose covers the enqueue select's closedCh
// branch: the queue is full and Close closes closedCh, which must unblock the
// blocked Write with ErrClosedPipe instead of hanging or panicking.
func TestAsyncWriter_WriteBlocksThenClose(t *testing.T) {
	bw := newBlockingWriter()
	w := NewAsyncWriter(bw, BufSize(4), QueueSize(2))

	done := make(chan struct{})
	var (
		n   int
		err error
	)
	go func() {
		n, err = w.Write([]byte("0123456789abcdef"))
		close(done)
	}()

	<-bw.started
	// The consumer holds one block, the queue holds two, the fourth send parks
	// in the enqueue select.
	require.Eventually(t, func() bool { return len(w.queue) == 2 }, time.Second, time.Millisecond)
	time.Sleep(10 * time.Millisecond)

	closeErr := make(chan error, 1)
	go func() { closeErr <- w.Close() }()

	<-done
	require.ErrorIs(t, err, io.ErrClosedPipe)
	require.Positive(t, n)
	require.Less(t, n, 16, "the block parked in the select must not be counted")
	close(bw.release)
	require.NoError(t, <-closeErr)
}

// TestAsyncWriter_WriteMidLoopError covers the error re-check between blocks.
func TestAsyncWriter_WriteMidLoopError(t *testing.T) {
	w := NewAsyncWriter(&failWriter{}, BufSize(4), QueueSize(1))

	var (
		n   int
		err error
	)
	done := make(chan struct{})
	go func() {
		n, err = w.Write([]byte(strings.Repeat("x", 1024)))
		close(done)
	}()

	<-done
	require.ErrorIs(t, err, errTestFail)
	require.Less(t, n, 1024)
	forceStop(w)
}

// TestAsyncWriter_WriteMidLoopClosed covers the closed re-check that runs
// between blocks. It is only reachable inside a small window (the enqueue select
// picks the send branch while closedCh is already closed), so it is repeated.
func TestAsyncWriter_WriteMidLoopClosed(t *testing.T) {
	for i := 0; i < 200; i++ {
		w := NewAsyncWriter(discard{}, BufSize(1), QueueSize(4))

		closed := make(chan struct{})
		go func() {
			close(w.closedCh)
			close(closed)
		}()

		n, err := w.Write([]byte("abcd"))
		<-closed
		if err != nil {
			require.ErrorIs(t, err, io.ErrClosedPipe, "闭后写必须报 ErrClosedPipe")
			require.LessOrEqual(t, n, 4)
			require.GreaterOrEqual(t, n, 0)
		} else {
			require.Equal(t, 4, n)
		}
		forceStop(w)
	}
}

// ── Flush ──

func TestAsyncWriter_Flush(t *testing.T) {
	tests := []struct {
		name      string
		opts      []Option
		prep      func(w *AsyncWriter) error
		wantErr   error
		wantSink  string
		wantQueue int
	}{
		{
			name:    "nothing buffered",
			opts:    []Option{BufSize(8)},
			wantErr: nil,
		},
		{
			name: "buffered bytes are enqueued",
			opts: []Option{BufSize(8)},
			prep: func(w *AsyncWriter) error {
				_, err := w.Write([]byte("abc"))
				return err
			},
			wantSink: "abc",
		},
		{
			name: "buffered bytes with deadline reset timer",
			opts: []Option{BufSize(8), Deadline(time.Minute)},
			prep: func(w *AsyncWriter) error {
				_, err := w.Write([]byte("abc"))
				return err
			},
			wantSink: "abc",
		},
		{
			name:    "recorded async error wins",
			opts:    []Option{BufSize(8)},
			prep:    func(w *AsyncWriter) error { w.asyncWriteErr.Add(errTestFail); return nil },
			wantErr: errTestFail,
		},
		{
			name:    "closed writer rejects flush",
			opts:    []Option{BufSize(8)},
			prep:    func(w *AsyncWriter) error { close(w.closedCh); return nil },
			wantErr: io.ErrClosedPipe,
		},
		{
			name: "empty buffer on closed writer still reports closed",
			opts: []Option{BufSize(8)},
			prep: func(w *AsyncWriter) error {
				close(w.closedCh)
				return nil
			},
			wantErr: io.ErrClosedPipe,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sink := &recordingSink{}
			w := NewAsyncWriter(sink, tt.opts...)
			if tt.prep != nil {
				require.NoError(t, tt.prep(w))
			}

			err := w.Flush()
			if tt.wantErr == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tt.wantErr)
			}

			if tt.wantSink != "" {
				require.Eventually(t, func() bool { return string(sink.bytes()) == tt.wantSink }, time.Second, time.Millisecond)
			}
			forceStop(w)
		})
	}
}

// TestAsyncWriter_FlushBlocksThenClose covers the Flush select's closedCh branch.
func TestAsyncWriter_FlushBlocksThenClose(t *testing.T) {
	bw := newBlockingWriter()
	w := NewAsyncWriter(bw, BufSize(4), QueueSize(1))

	// two full blocks plus a partial one: the queue ends up full and two bytes
	// stay buffered, so Flush has to block on the enqueue select.
	_, err := w.Write([]byte("0123456789"))
	require.NoError(t, err)

	<-bw.started
	require.Eventually(t, func() bool { return len(w.queue) == 1 }, time.Second, time.Millisecond)

	errCh := make(chan error, 1)
	go func() { errCh <- w.Close() }()

	require.ErrorIs(t, w.Flush(), io.ErrClosedPipe)
	close(bw.release)
	require.NoError(t, <-errCh)
}

// ── Close ──

func TestAsyncWriter_Close(t *testing.T) {
	tests := []struct {
		name     string
		opts     []Option
		sink     io.Writer
		prep     func(t *testing.T, w *AsyncWriter)
		wantErr  error
		wantSink string
	}{
		{
			name: "never written",
			opts: []Option{BufSize(8)},
			sink: discard{},
		},
		{
			name:     "flushes buffered bytes",
			opts:     []Option{BufSize(8)},
			sink:     &recordingSink{},
			wantSink: "abc",
			prep: func(t *testing.T, w *AsyncWriter) {
				_, err := w.Write([]byte("abc"))
				require.NoError(t, err)
			},
		},
		{
			name:     "skips flush when an async error is pending",
			opts:     []Option{BufSize(8)},
			sink:     &recordingSink{},
			wantErr:  errTestFail,
			wantSink: "",
			prep: func(t *testing.T, w *AsyncWriter) {
				_, err := w.Write([]byte("abc"))
				require.NoError(t, err)
				w.asyncWriteErr.Add(errTestFail)
			},
		},
		{
			name:    "reports underlying write failure",
			opts:    []Option{BufSize(4), QueueSize(2)},
			sink:    &failWriter{},
			wantErr: errTestFail,
			prep: func(t *testing.T, w *AsyncWriter) {
				_, err := w.Write([]byte("abcdefgh"))
				require.NoError(t, err)
			},
		},
		{
			name:    "reports short write",
			opts:    []Option{BufSize(4), QueueSize(2)},
			sink:    &shortWriter{},
			wantErr: io.ErrShortWrite,
			prep: func(t *testing.T, w *AsyncWriter) {
				_, err := w.Write([]byte("abcdefgh"))
				require.NoError(t, err)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := NewAsyncWriter(tt.sink, tt.opts...)
			if tt.prep != nil {
				tt.prep(t, w)
			}

			err := w.Close()
			if tt.wantErr == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tt.wantErr)
			}
			if rs, ok := tt.sink.(*recordingSink); ok {
				require.Equal(t, tt.wantSink, string(rs.bytes()))
			}

			// Close 幂等: 第二次不重跑关闭流程, 且返回与第一次相同的结果
			err = w.Close()
			if tt.wantErr == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tt.wantErr)
			}
		})
	}
}

// ── deadline ──

func TestAsyncWriter_DeadlineFlushFires(t *testing.T) {
	sink := &recordingSink{}
	w := NewAsyncWriter(sink, BufSize(64), Deadline(2*time.Millisecond), DeadlineFlushMinSize(1))

	_, err := w.Write([]byte("abc"))
	require.NoError(t, err)

	require.Eventually(t, func() bool { return string(sink.bytes()) == "abc" }, time.Second, time.Millisecond)
	require.NoError(t, w.Close())
}

func TestAsyncWriter_DeadlineFlushSkipsBelowMinSize(t *testing.T) {
	sink := &recordingSink{}
	w := NewAsyncWriter(sink, BufSize(64), Deadline(2*time.Millisecond), DeadlineFlushMinSize(100))

	_, err := w.Write([]byte("abc"))
	require.NoError(t, err)

	time.Sleep(20 * time.Millisecond)
	require.Empty(t, sink.bytes())

	require.NoError(t, w.Close())
	require.Equal(t, "abc", string(sink.bytes()))
}

// TestAsyncWriter_DeadlineStopsWhenClosed covers deadlineFlush reporting
// "closed" to the deadline goroutine, which then exits.
func TestAsyncWriter_DeadlineStopsWhenClosed(t *testing.T) {
	sink := &recordingSink{}
	w := NewAsyncWriter(sink, BufSize(64), Deadline(time.Millisecond), DeadlineFlushMinSize(1))
	_, err := w.Write([]byte("abc"))
	require.NoError(t, err)

	// Hold mu so the deadline goroutine parks inside deadlineFlush after the
	// timer fires; closing closedCh then makes it observe the closed state.
	w.mu.Lock()
	time.Sleep(5 * time.Millisecond)
	close(w.closedCh)
	w.mu.Unlock()

	// 让 deadline goroutine 有机会观察到 closed 并退出
	time.Sleep(5 * time.Millisecond)
	require.Empty(t, sink.bytes(), "关闭后 deadline flush 不得再写 sink")
	forceStop(w)
}

func TestAsyncWriter_DeadlineFlushTable(t *testing.T) {
	tests := []struct {
		name       string
		opts       []Option
		prep       func(w *AsyncWriter)
		wantOK     bool
		wantBufNil bool
	}{
		{
			name:       "closed returns false",
			opts:       []Option{BufSize(8), Deadline(time.Minute)},
			prep:       func(w *AsyncWriter) { close(w.closedCh) },
			wantOK:     false,
			wantBufNil: true,
		},
		{
			name: "async error skips flush",
			opts: []Option{BufSize(8), Deadline(time.Minute)},
			prep: func(w *AsyncWriter) {
				_, _ = w.Write([]byte("abc"))
				w.asyncWriteErr.Add(errTestFail)
			},
			wantOK:     true,
			wantBufNil: false,
		},
		{
			name:       "empty buffer",
			opts:       []Option{BufSize(8), Deadline(time.Minute)},
			prep:       func(w *AsyncWriter) {},
			wantOK:     true,
			wantBufNil: true,
		},
		{
			name: "below min size",
			opts: []Option{BufSize(8), Deadline(time.Minute), DeadlineFlushMinSize(10)},
			prep: func(w *AsyncWriter) {
				_, _ = w.Write([]byte("abc"))
			},
			wantOK:     true,
			wantBufNil: false,
		},
		{
			name: "full queue keeps buffered bytes",
			opts: []Option{BufSize(4), QueueSize(1), Deadline(time.Minute)},
			prep: func(w *AsyncWriter) {
				// No consumer started, so the queue stays full and the
				// non-blocking hand-over has to fall through to the default.
				w.buf = make([]byte, 2, 4)
				w.queue <- make([]byte, 4)
			},
			wantOK:     true,
			wantBufNil: false,
		},
		{
			name: "flush pushes buffer to queue",
			opts: []Option{BufSize(8), QueueSize(2), Deadline(time.Minute)},
			prep: func(w *AsyncWriter) {
				_, _ = w.Write([]byte("abc"))
			},
			wantOK:     true,
			wantBufNil: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := NewAsyncWriter(discard{}, tt.opts...)
			if tt.prep != nil {
				tt.prep(w)
			}

			ok := w.deadlineFlush()
			require.Equal(t, tt.wantOK, ok)
			if tt.wantBufNil {
				require.Nil(t, w.buf, "buffer must be handed over to the queue")
			} else {
				require.NotNil(t, w.buf, "buffer must be kept")
			}
			forceStop(w)
		})
	}
}

// ── internals ──

func TestAsyncWriter_IsClosed(t *testing.T) {
	w := NewAsyncWriter(discard{}, BufSize(8))
	require.False(t, w.isClosed())

	close(w.closedCh)
	require.True(t, w.isClosed())
	forceStop(w)
}

func TestAsyncWriter_BufPool(t *testing.T) {
	t.Run("allocBuf takes a recycled buffer", func(t *testing.T) {
		w := NewAsyncWriter(discard{}, BufSize(8))
		w.bufChan <- make([]byte, 0, 8)

		buf := w.allocBuf()
		require.Equal(t, 0, len(buf))
		require.Equal(t, 8, cap(buf))
	})

	t.Run("allocBuf allocates when pool is empty", func(t *testing.T) {
		w := NewAsyncWriter(discard{}, BufSize(8))

		buf := w.allocBuf()
		require.Equal(t, 0, len(buf))
		require.Equal(t, 8, cap(buf))
	})

	t.Run("recycleBuf returns buffer to pool", func(t *testing.T) {
		w := NewAsyncWriter(discard{}, BufSize(8))
		w.recycleBuf(make([]byte, 0, 8))

		require.Len(t, w.bufChan, 1)
	})

	t.Run("recycleBuf drops buffer when pool is full", func(t *testing.T) {
		w := NewAsyncWriter(discard{}, BufSize(8))
		for i := 0; i < cap(w.bufChan); i++ {
			w.bufChan <- make([]byte, 0, 8)
		}

		w.recycleBuf(make([]byte, 0, 8))

		require.Len(t, w.bufChan, cap(w.bufChan))
	})
}

func TestAsyncWriter_StartOnce(t *testing.T) {
	w := NewAsyncWriter(discard{}, BufSize(8))

	w.mu.Lock()
	w.startAsyncOnceLocked()
	started := w.started
	w.mu.Unlock()
	require.True(t, started)

	// second call must be a no-op and must not spawn another consumer
	w.mu.Lock()
	w.startAsyncOnceLocked()
	w.mu.Unlock()

	forceStop(w)
}

func TestAsyncWriter_AsyncWriteSkipsRemainingAfterError(t *testing.T) {
	w := NewAsyncWriter(&failWriter{}, BufSize(4), QueueSize(4))

	_, err := w.Write([]byte("abcdefgh"))
	require.NoError(t, err)

	require.Eventually(t, func() bool { return w.asyncWriteErr.Has() }, time.Second, time.Millisecond)
	require.Eventually(t, func() bool { return len(w.queue) == 0 }, time.Second, time.Millisecond)

	require.ErrorIs(t, w.Close(), errTestFail)
}

// TestAsyncWriter_ConcurrentCloseWrite is the regression guard for the
// send-on-closed-channel panic: Write blocks on a full queue while Close runs.
func TestAsyncWriter_ConcurrentCloseWrite(t *testing.T) {
	for i := 0; i < 100; i++ {
		w := NewAsyncWriter(discard{}, BufSize(8), QueueSize(1))

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_, _ = w.Write([]byte("0123456789abcdef"))
			}
		}()

		time.Sleep(100 * time.Microsecond)
		require.NoError(t, w.Close())
		wg.Wait()
	}
}

// ── options ──

func TestOptions(t *testing.T) {
	tests := []struct {
		name string
		opt  Option
		want option
	}{
		{
			name: "buf size applied",
			opt:  BufSize(16),
			want: option{bufSize: 16},
		},
		{
			name: "non positive buf size ignored",
			opt:  BufSize(0),
			want: option{bufSize: 32 * 1024},
		},
		{
			name: "queue size applied",
			opt:  QueueSize(3),
			want: option{bufSize: 32 * 1024, queueSize: 3},
		},
		{
			name: "non positive queue size ignored",
			opt:  QueueSize(-1),
			want: option{bufSize: 32 * 1024},
		},
		{
			name: "deadline applied",
			opt:  Deadline(time.Second),
			want: option{bufSize: 32 * 1024, deadline: time.Second},
		},
		{
			name: "non positive deadline ignored",
			opt:  Deadline(0),
			want: option{bufSize: 32 * 1024},
		},
		{
			name: "deadline flush min size applied",
			opt:  DeadlineFlushMinSize(7),
			want: option{bufSize: 32 * 1024, deadlineFlushMinSize: 7},
		},
		{
			name: "non positive deadline flush min size ignored",
			opt:  DeadlineFlushMinSize(-1),
			want: option{bufSize: 32 * 1024},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := NewAsyncWriter(discard{}, tt.opt)
			require.Equal(t, tt.want, w.opt)
		})
	}
}

// CloseWithError 用于 pipeline 失败时的强制关闭: 丢弃缓冲, 不得 flush 给下游。
func TestAsyncWriterCloseWithError(t *testing.T) {
	t.Run("drops buffered tail", func(t *testing.T) {
		var dst bytes.Buffer
		w := NewAsyncWriter(&dst, BufSize(1024), QueueSize(4))

		_, err := w.Write([]byte("hello"))
		require.NoError(t, err)

		require.NoError(t, w.CloseWithError(errors.New("pipeline failed")))
		require.Empty(t, dst.String(), "CloseWithError 不得把缓冲 flush 给下游")
	})

	t.Run("nil error behaves like Close", func(t *testing.T) {
		var dst bytes.Buffer
		w := NewAsyncWriter(&dst, BufSize(1024), QueueSize(4))

		_, err := w.Write([]byte("hello"))
		require.NoError(t, err)

		require.NoError(t, w.CloseWithError(nil))
		require.Equal(t, "hello", dst.String(), "err 为 nil 时等价于 Close, 必须 flush")
	})

	t.Run("rejects further writes", func(t *testing.T) {
		var dst bytes.Buffer
		w := NewAsyncWriter(&dst, BufSize(1024), QueueSize(4))

		require.NoError(t, w.CloseWithError(errors.New("boom")))

		_, err := w.Write([]byte("x"))
		require.Error(t, err)
	})
}

func TestNewAsyncWriterNilWriter(t *testing.T) {
	require.PanicsWithValue(t, "nil writer", func() { NewAsyncWriter(nil) })

	var typedNil *bytes.Buffer
	require.PanicsWithValue(t, "nil writer", func() { NewAsyncWriter(typedNil) })
}
