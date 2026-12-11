package pipeline

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"
)

var errBoom = errors.New("boom")

// 以下替身被本包的其它 _test.go 使用; 这里引用一次, 让单文件 unused 分析器能
// 识别到跨文件使用 (Go 编译器本身会跨文件解析, 此块仅为分析器提供索引)。
var _ = []any{
	&failingCloser{}, &panickingCloser{}, newBlockingCloser(nil), &countCloser{},
	&flusherErr{}, &flusherNoErrT{}, &closerWriterT{}, &closerReaderT{},
	noopWorker{}, failWorker{}, panicWorker{}, ctxWaitWorker{}, gatedWorker{},
	delayedDrainWorker{}, zcWorker{}, zcWaitWorker{}, copyWorkerT{},
	errBoom,
}

// ── closers / readers / writers ─────────────────────────────────────────────

type failingCloser struct {
	err    error
	closed bool
}

func (c *failingCloser) Close() error                { c.closed = true; return c.err }
func (c *failingCloser) Read([]byte) (int, error)    { return 0, io.EOF }
func (c *failingCloser) Write(p []byte) (int, error) { return len(p), nil }

type panickingCloser struct{}

func (panickingCloser) Close() error                { panic("close panic") }
func (panickingCloser) Read([]byte) (int, error)    { return 0, io.EOF }
func (panickingCloser) Write(p []byte) (int, error) { return len(p), nil }

// blockingCloser 的 Close 阻塞直到 release 关闭; 用于在 close 进行中注入取消。
type blockingCloser struct {
	started chan struct{}
	once    sync.Once
	release chan struct{}
	err     error
}

func (c *blockingCloser) Close() error {
	c.once.Do(func() { close(c.started) })
	<-c.release
	return c.err
}

func (c *blockingCloser) Read([]byte) (int, error)    { return 0, io.EOF }
func (c *blockingCloser) Write(p []byte) (int, error) { return len(p), nil }

func newBlockingCloser(err error) *blockingCloser {
	return &blockingCloser{started: make(chan struct{}), release: make(chan struct{}), err: err}
}

// countCloser 计数 Close 调用次数, 验证 closeOnce 语义。
type countCloser struct {
	n   int
	err error
}

func (c *countCloser) Close() error                { c.n++; return c.err }
func (c *countCloser) Read([]byte) (int, error)    { return 0, io.EOF }
func (c *countCloser) Write(p []byte) (int, error) { return len(p), nil }

type flusherErr struct {
	err error
	n   int
}

func (f *flusherErr) Write(p []byte) (int, error) { return len(p), nil }
func (f *flusherErr) Flush() error                { f.n++; return f.err }

type flusherNoErrT struct{ n int }

func (f *flusherNoErrT) Write(p []byte) (int, error) { return len(p), nil }
func (f *flusherNoErrT) Flush()                      { f.n++ }

type closerWriterT struct {
	err    error
	closed bool
}

func (w *closerWriterT) Write(p []byte) (int, error) { return len(p), nil }
func (w *closerWriterT) Close() error                { w.closed = true; return w.err }

type closerReaderT struct {
	err    error
	closed bool
}

func (r *closerReaderT) Read([]byte) (int, error) { return 0, io.EOF }
func (r *closerReaderT) Close() error             { r.closed = true; return r.err }

// ── workers ─────────────────────────────────────────────────────────────────

type noopWorker struct{}

func (noopWorker) Run(context.Context, io.Reader, io.Writer) error { return nil }

type failWorker struct{ err error }

func (w failWorker) Run(context.Context, io.Reader, io.Writer) error { return w.err }

type panicWorker struct{}

func (panicWorker) Run(context.Context, io.Reader, io.Writer) error { panic("run boom") }

// ctxWaitWorker 等到 ctx 结束后返回 nil, 覆盖 runErr==nil 但 ctx 已取消的分支。
type ctxWaitWorker struct {
	started chan struct{}
}

func (w ctxWaitWorker) Run(ctx context.Context, _ io.Reader, _ io.Writer) error {
	if w.started != nil {
		close(w.started)
	}
	<-ctx.Done()
	return nil
}

// gatedWorker 启动即发信号, 直到 release 才返回 nil。
type gatedWorker struct {
	started chan struct{}
	release chan struct{}
}

func (w gatedWorker) Run(context.Context, io.Reader, io.Writer) error {
	close(w.started)
	<-w.release
	return nil
}

// delayedDrainWorker 声明 AbortDelay, 阻塞读取直到 EOF/错误。
type delayedDrainWorker struct{ d time.Duration }

func (w delayedDrainWorker) AbortDelay() time.Duration { return w.d }
func (w delayedDrainWorker) Run(_ context.Context, r io.Reader, _ io.Writer) error {
	_, err := io.Copy(io.Discard, r)
	return err
}

type zcWorker struct{ zc bool }

func (w zcWorker) SupportZeroCopy() bool                           { return w.zc }
func (w zcWorker) Run(context.Context, io.Reader, io.Writer) error { return nil }

// copyWorkerT 把 r 原样拷到 w, 模拟真实数据流。
type copyWorkerT struct{}

func (copyWorkerT) Run(_ context.Context, r io.Reader, w io.Writer) error {
	_, err := io.Copy(w, r)
	return err
}

// zcWaitWorker 声明 zero-copy 并阻塞至 ctx 结束, 用于可确定性的取消测试。
type zcWaitWorker struct{}

func (zcWaitWorker) SupportZeroCopy() bool { return true }
func (zcWaitWorker) Run(ctx context.Context, _ io.Reader, _ io.Writer) error {
	<-ctx.Done()
	return nil
}
