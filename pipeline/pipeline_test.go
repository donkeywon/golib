package pipeline

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNew(t *testing.T) {
	p := New()
	require.NotNil(t, p)
	assert.Empty(t, p.stages)
}

func TestFromToStage(t *testing.T) {
	t.Run("From clones wrappers", func(t *testing.T) {
		p := New().From(strings.NewReader("x"), BufRead(8), BufRead(16))
		assert.Len(t, p.srcWrappers, 2)
	})

	t.Run("To clones wrappers", func(t *testing.T) {
		p := New().To(&bytes.Buffer{}, BufWrite(8))
		assert.Len(t, p.dstWrappers, 1)
	})

	t.Run("Stage panics on nil worker", func(t *testing.T) {
		assert.PanicsWithValue(t, "nil worker", func() { New().Stage(nil) })
	})

	t.Run("Stage skips nil options", func(t *testing.T) {
		p := New().Stage(noopWorker{}, nil, WrapReader(BufRead(8)))
		assert.Len(t, p.stages, 1)
		assert.Len(t, p.stages[0].rWrappers, 1)
	})
}

func TestUseOSPipe(t *testing.T) {
	zc := stage{worker: zcWorker{zc: true}}
	nzc := stage{worker: zcWorker{zc: false}}
	zcWrap := stage{worker: zcWorker{zc: true}, wWrappers: []WriterWrapFunc{BufWrite(8)}}
	nzcWrap := stage{worker: zcWorker{zc: false}, rWrappers: []ReaderWrapFunc{BufRead(8)}}

	for _, needsBoth := range []bool{false, true} {
		name := "linux-mode (either side)"
		if needsBoth {
			name = "windows-mode (both sides)"
		}
		t.Run(name, func(t *testing.T) {
			old := osPipeNeedsBothSides
			osPipeNeedsBothSides = needsBoth
			defer func() { osPipeNeedsBothSides = old }()

			tests := []struct {
				name     string
				up, down stage
				want     bool
			}{
				{"both zc", zc, zc, true},
				{"up only", zc, nzc, !needsBoth},
				{"down only", nzc, zc, !needsBoth},
				{"neither", nzc, nzc, false},
				{"up wrapper disables", zcWrap, zc, !needsBoth},
				{"down wrapper disables", zc, nzcWrap, !needsBoth},
			}
			for _, tc := range tests {
				t.Run(tc.name, func(t *testing.T) {
					assert.Equal(t, tc.want, useOSPipe(&tc.up, &tc.down))
				})
			}
		})
	}
}

func TestCloseSetupOnErr(t *testing.T) {
	t.Run("all nil", func(t *testing.T) {
		require.NoError(t, closeSetupOnErr(nil, nil, nil, nil))
	})

	t.Run("joins src and dst errors", func(t *testing.T) {
		err := closeSetupOnErr(nil, &failingCloser{err: errBoom}, &failingCloser{err: errBoom}, errBoom)
		require.Error(t, err)
	})

	t.Run("closes os pipes", func(t *testing.T) {
		pr, pw, err := os.Pipe()
		require.NoError(t, err)
		err = closeSetupOnErr([]io.Closer{pr, pw}, nil, nil, errBoom)
		require.NoError(t, err)
	})
}

// ── Run ─────────────────────────────────────────────────────────────────────

func TestRun(t *testing.T) {
	t.Run("no stages panics", func(t *testing.T) {
		assert.PanicsWithValue(t, "no stages", func() { _ = New().Run(context.Background()) })
	})

	t.Run("pre-canceled ctx returns early", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		var src bytes.Buffer
		var dst bytes.Buffer
		err := New().From(&src).Stage(noopWorker{}).To(&dst).Run(ctx)
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("pre-canceled ctx joins close errors", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := New().
			From(&failingCloser{err: errBoom}).
			Stage(noopWorker{}).
			To(&failingCloser{err: errBoom}).
			Run(ctx)
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Contains(t, err.Error(), "close failed")
	})

	t.Run("success end to end with wrappers", func(t *testing.T) {
		var teeSide, multiSide bytes.Buffer
		var out bytes.Buffer
		p := New().
			From(strings.NewReader("hello"), Tee(&teeSide)).
			Stage(copyWorkerT{}, WrapReader(BufRead(16))).
			Stage(copyWorkerT{}, WrapWriter(BufWrite(16))).
			To(&out, MultiWrite(&multiSide))
		require.NoError(t, p.Run(context.Background()))
		assert.Equal(t, "hello", out.String())
		assert.Equal(t, "hello", teeSide.String(), "Tee 旁路必须收到完整数据")
		assert.Equal(t, "hello", multiSide.String(), "MultiWrite 旁路必须收到完整数据")
	})

	t.Run("stage failure joins all errors", func(t *testing.T) {
		var out bytes.Buffer
		p := New().
			From(strings.NewReader("x")).
			Stage(ctxWaitWorker{}).
			Stage(failWorker{err: errBoom}).
			Stage(ctxWaitWorker{}).
			To(&out)
		err := p.Run(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "pipeline worker failed")
	})

	t.Run("os pipe failure", func(t *testing.T) {
		old := createOSPipe
		defer func() { createOSPipe = old }()

		calls := 0
		createOSPipe = func() (*os.File, *os.File, error) {
			calls++
			if calls == 2 {
				return nil, nil, errBoom
			}
			return old()
		}

		var out bytes.Buffer
		p := New().
			From(strings.NewReader("x")).
			Stage(zcWorker{zc: true}).
			Stage(zcWorker{zc: true}).
			Stage(zcWorker{zc: true}).
			To(&out)
		err := p.Run(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "create os pipe failed")
	})

	t.Run("os pipe failure joins close errors", func(t *testing.T) {
		old := createOSPipe
		defer func() { createOSPipe = old }()

		calls := 0
		createOSPipe = func() (*os.File, *os.File, error) {
			calls++
			if calls == 2 {
				return nil, nil, errBoom
			}
			return old()
		}

		p := New().
			From(&failingCloser{err: errBoom}).
			Stage(zcWorker{zc: true}).
			Stage(zcWorker{zc: true}).
			Stage(zcWorker{zc: true}).
			To(&failingCloser{err: errBoom})
		err := p.Run(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "create os pipe failed")
		assert.Contains(t, err.Error(), "close failed")
	})

	t.Run("cancel propagates to all stages", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var out bytes.Buffer
		p := New().
			From(strings.NewReader("x")).
			Stage(ctxWaitWorker{}).
			Stage(ctxWaitWorker{}).
			To(&out)

		done := make(chan error, 1)
		go func() {
			time.Sleep(20 * time.Millisecond)
			cancel()
		}()
		go func() { done <- p.Run(ctx) }()

		select {
		case err := <-done:
			require.Error(t, err)
			assert.ErrorIs(t, err, context.Canceled)
		case <-time.After(5 * time.Second):
			t.Fatal("Run did not return after cancel")
		}
	})
}

// ── runStage ────────────────────────────────────────────────────────────────

func newChains(t *testing.T, r io.Reader, w io.Writer) (*ioChain[io.Reader], *ioChain[io.Writer]) {
	t.Helper()
	return newReaderChain(r, nil, false), newWriterChain(w, nil, false)
}

func TestRunStage(t *testing.T) {
	t.Run("happy path", func(t *testing.T) {
		runCtx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)

		in, out := newChains(t, strings.NewReader("x"), &bytes.Buffer{})
		require.NoError(t, runStage(runCtx, cancel, 0, noopWorker{}, in, out))
	})

	t.Run("worker error is wrapped", func(t *testing.T) {
		runCtx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)

		in, out := newChains(t, strings.NewReader("x"), &bytes.Buffer{})
		err := runStage(runCtx, cancel, 3, failWorker{err: errBoom}, in, out)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "pipeline worker failed")
		assert.Contains(t, err.Error(), "boom")
	})

	t.Run("worker panic is recovered and not wrapped", func(t *testing.T) {
		runCtx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)

		in, out := newChains(t, strings.NewReader("x"), &bytes.Buffer{})
		err := runStage(runCtx, cancel, 0, panicWorker{}, in, out)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "panic on run worker")
		assert.NotContains(t, err.Error(), "pipeline worker failed", "panic 错误不再重复包装")
	})

	t.Run("worker returns nil after ctx canceled", func(t *testing.T) {
		runCtx, cancel := context.WithCancelCause(context.Background())
		in, out := newChains(t, strings.NewReader("x"), &bytes.Buffer{})

		done := make(chan error, 1)
		go func() { done <- runStage(runCtx, cancel, 0, ctxWaitWorker{}, in, out) }()
		time.Sleep(10 * time.Millisecond)
		cancel(nil)

		err := <-done
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("force close passes the run error as cause", func(t *testing.T) {
		runCtx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)

		cwe := &closeWithErrorT{}
		in := newReaderChain(strings.NewReader("x"), nil, false)
		out := newWriterChain(cwe, nil, false)

		err := runStage(runCtx, cancel, 0, failWorker{err: errBoom}, in, out)
		require.Error(t, err)
		assert.True(t, cwe.aborted, "失败路径必须走 CloseWithError")
		assert.ErrorIs(t, cwe.cause, errBoom, "必须把真实 runErr 当成 cause 传下去")
	})

	t.Run("run error joins close error", func(t *testing.T) {
		runCtx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)

		in := newReaderChain(&failingCloser{err: errBoom}, nil, false)
		out := newWriterChain(&bytes.Buffer{}, nil, false)
		err := runStage(runCtx, cancel, 0, failWorker{err: errBoom}, in, out)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "close failed")
	})

	t.Run("graceful close of src fails", func(t *testing.T) {
		runCtx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)

		in := newReaderChain(&failingCloser{err: errBoom}, nil, false)
		out := newWriterChain(&bytes.Buffer{}, nil, false)
		err := runStage(runCtx, cancel, 0, noopWorker{}, in, out)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "close failed")
	})

	t.Run("cancel during src close returns ctx err", func(t *testing.T) {
		runCtx, cancel := context.WithCancelCause(context.Background())

		bc := newBlockingCloser(nil)
		in := newReaderChain(bc, nil, false)
		out := newWriterChain(&bytes.Buffer{}, nil, false)

		done := make(chan error, 1)
		go func() { done <- runStage(runCtx, cancel, 0, noopWorker{}, in, out) }()

		<-bc.started
		cancel(nil)
		close(bc.release)

		err := <-done
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("cancel during src close joins force close error", func(t *testing.T) {
		runCtx, cancel := context.WithCancelCause(context.Background())

		bc := newBlockingCloser(nil)
		in := newReaderChain(bc, nil, false)
		out := newWriterChain(&failingCloser{err: errBoom}, nil, false)

		done := make(chan error, 1)
		go func() { done <- runStage(runCtx, cancel, 0, noopWorker{}, in, out) }()

		<-bc.started
		cancel(nil)
		close(bc.release)

		err := <-done
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Contains(t, err.Error(), "close failed")
	})

	t.Run("dst close error cancels and reports", func(t *testing.T) {
		runCtx, cancel := context.WithCancelCause(context.Background())

		in := newReaderChain(strings.NewReader("x"), nil, false)
		out := newWriterChain(&failingCloser{err: errBoom}, nil, false)

		err := runStage(runCtx, cancel, 0, noopWorker{}, in, out)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "close failed")
		require.Error(t, runCtx.Err(), "dst close 失败必须触发 cancel")
	})

	t.Run("cancel during dst close reports aborted", func(t *testing.T) {
		runCtx, cancel := context.WithCancelCause(context.Background())

		bc := newBlockingCloser(nil)
		in := newReaderChain(strings.NewReader("x"), nil, false)
		out := newWriterChain(bc, nil, false)

		done := make(chan error, 1)
		go func() { done <- runStage(runCtx, cancel, 0, noopWorker{}, in, out) }()

		<-bc.started
		cancel(nil)
		close(bc.release)

		err := <-done
		require.ErrorIs(t, err, context.Canceled, "close 期间取消, 结束后必须报 ctx 错误")
	})

	t.Run("abort delay timer set and stopped on finish", func(t *testing.T) {
		runCtx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)

		started := make(chan struct{})
		release := make(chan struct{})
		w := gatedWorker{started: started, release: release}
		// 包装一层 AbortDelay: 用 delayedDrainWorker 变体但以 gate 方式返回
		wDelayed := &abortDelayWrapper{Worker: w, d: time.Hour}

		in, out := newChains(t, strings.NewReader("x"), &bytes.Buffer{})
		done := make(chan error, 1)
		go func() { done <- runStage(runCtx, cancel, 0, wDelayed, in, out) }()

		<-started
		cancel(nil) // 触发 AfterFunc 回调, 设置 delayT
		close(release)

		err := <-done
		require.ErrorIs(t, err, context.Canceled, "worker 返回 nil 但 ctx 已取消")
	})

	t.Run("abort delay timer fires and unblocks worker", func(t *testing.T) {
		runCtx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)

		pr, pw := io.Pipe()
		defer pw.Close()
		in := newReaderChain(pr, nil, false)
		out := newWriterChain(&bytes.Buffer{}, nil, false)

		done := make(chan error, 1)
		go func() { done <- runStage(runCtx, cancel, 0, delayedDrainWorker{d: 50 * time.Millisecond}, in, out) }()

		time.Sleep(20 * time.Millisecond)
		cancel(nil)

		select {
		case err := <-done:
			require.Error(t, err, "abort 解开阻塞读后 worker 以错误返回")
		case <-time.After(3 * time.Second):
			t.Fatal("abort timer 未解开阻塞的 worker")
		}
	})
}

// abortDelayWrapper 给任意 Worker 附加 AbortDelay 能力。
type abortDelayWrapper struct {
	Worker
	d time.Duration
}

func (w *abortDelayWrapper) AbortDelay() time.Duration { return w.d }

func TestRunZeroCopyCancelReturns(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	p := New().
		From(strings.NewReader("x")).
		Stage(zcWaitWorker{}).
		Stage(zcWaitWorker{}).
		To(&bytes.Buffer{})

	done := make(chan error, 1)
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	go func() { done <- p.Run(ctx) }()

	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("zero-copy pipeline did not return after cancel")
	}
}

var _ = errors.Is // keep errors import if fixtures change
