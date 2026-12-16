package aio

import (
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/donkeywon/golib/errs"
	"github.com/donkeywon/golib/util/reflects"
)

// AsyncWriter buffers writes and flushes them from a background goroutine.
type AsyncWriter struct {
	opt option
	w   io.Writer

	queue          chan []byte
	bufChan        chan []byte
	closedCh       chan struct{}
	asyncWriteDone chan struct{}
	asyncWriteErr  errs.LoadOnceError

	mu            sync.Mutex
	buf           []byte
	started       bool
	deadlineTimer *time.Timer

	aborted   atomic.Bool
	closeOnce sync.Once
	closeErr  error
}

// NewAsyncWriter wraps w with an asynchronous writer.
func NewAsyncWriter(w io.Writer, opts ...Option) *AsyncWriter {
	if reflects.IsNil(w) {
		panic("nil writer")
	}
	aw := &AsyncWriter{
		w:              w,
		opt:            newOption(),
		closedCh:       make(chan struct{}),
		asyncWriteDone: make(chan struct{}),
	}
	for _, o := range opts {
		o(&aw.opt)
	}
	aw.queue = make(chan []byte, aw.opt.queueSize)
	aw.bufChan = make(chan []byte, aw.opt.queueSize+2)
	return aw
}

func (w *AsyncWriter) Write(p []byte) (n int, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if err = w.asyncWriteErr.Load(); err != nil {
		return 0, err
	}
	if w.isClosed() {
		return 0, io.ErrClosedPipe
	}
	if len(p) == 0 {
		return 0, nil
	}

	w.startAsyncOnceLocked()

	for len(p) > 0 {
		if w.buf == nil {
			w.buf = w.allocBuf()
		}

		prevLen := len(w.buf)
		nc := copy(w.buf[prevLen:cap(w.buf)], p)
		w.buf = w.buf[:prevLen+nc]
		p = p[nc:]

		if len(w.buf) < cap(w.buf) {
			n += nc
			break
		}

		select {
		case w.queue <- w.buf:
			w.buf = nil
			w.resetDeadlineLocked()
			n += nc
		case <-w.closedCh:
			w.buf = w.buf[:prevLen]
			return n, io.ErrClosedPipe
		}

		if len(p) > 0 {
			if err = w.asyncWriteErr.Load(); err != nil {
				return n, err
			}
			if w.isClosed() {
				return n, io.ErrClosedPipe
			}
		}
	}
	return n, nil
}

func (w *AsyncWriter) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if err := w.asyncWriteErr.Load(); err != nil {
		return err
	}
	if w.isClosed() {
		return io.ErrClosedPipe
	}
	if len(w.buf) == 0 {
		return nil
	}

	select {
	case w.queue <- w.buf:
		w.buf = nil
		w.resetDeadlineLocked()
		return nil
	case <-w.closedCh:
		return io.ErrClosedPipe
	}
}

func (w *AsyncWriter) isClosed() bool {
	select {
	case <-w.closedCh:
		return true
	default:
		return false
	}
}

var _ interface {
	io.Closer
	CloseWithError(error) error
} = (*AsyncWriter)(nil)

func (w *AsyncWriter) Close() error {
	return w.close(false)
}

func (w *AsyncWriter) CloseWithError(err error) error {
	if err == nil {
		return w.Close()
	}
	return w.close(true)
}

func (w *AsyncWriter) close(abort bool) error {
	w.closeOnce.Do(func() {
		if abort {
			w.aborted.Store(true)
		}
		close(w.closedCh)

		w.mu.Lock()
		if w.deadlineTimer != nil {
			w.deadlineTimer.Stop()
		}
		buf := w.buf
		w.buf = nil
		started := w.started
		w.mu.Unlock()

		if !abort && started && len(buf) > 0 && !w.asyncWriteErr.Has() {
			w.queue <- buf
		}
		close(w.queue)

		if started {
			<-w.asyncWriteDone
		}

		if !abort {
			w.closeErr = w.asyncWriteErr.LoadOnce()
		}
	})
	if abort {
		return nil
	}
	return w.closeErr
}

func (w *AsyncWriter) startAsyncOnceLocked() {
	if w.started {
		return
	}
	w.started = true
	go w.asyncWrite()
	if w.opt.deadline > 0 {
		w.deadlineTimer = time.NewTimer(w.opt.deadline)
		go w.deadline()
	}
}

func (w *AsyncWriter) asyncWrite() {
	defer close(w.asyncWriteDone)

	for buf := range w.queue {
		if w.aborted.Load() || w.asyncWriteErr.Has() {
			w.recycleBuf(buf)
			continue
		}

		nw, err := w.w.Write(buf)
		w.recycleBuf(buf)
		if err != nil {
			w.asyncWriteErr.Add(err)
		} else if nw < len(buf) {
			w.asyncWriteErr.Add(io.ErrShortWrite)
		}
	}
}

func (w *AsyncWriter) allocBuf() []byte {
	select {
	case buf := <-w.bufChan:
		return buf[:0]
	default:
		return make([]byte, 0, w.opt.bufSize)
	}
}

func (w *AsyncWriter) recycleBuf(buf []byte) {
	select {
	case w.bufChan <- buf[:0]:
	default:
	}
}

func (w *AsyncWriter) resetDeadlineLocked() {
	if w.deadlineTimer != nil {
		w.deadlineTimer.Reset(w.opt.deadline)
	}
}

func (w *AsyncWriter) deadline() {
	defer w.deadlineTimer.Stop()

	for {
		select {
		case <-w.closedCh:
			return
		case <-w.deadlineTimer.C:
			if !w.deadlineFlush() {
				return
			}
		}
	}
}

func (w *AsyncWriter) deadlineFlush() bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.isClosed() {
		return false
	}
	defer w.resetDeadlineLocked()

	if w.asyncWriteErr.Has() || len(w.buf) == 0 || len(w.buf) < w.opt.deadlineFlushMinSize {
		return true
	}
	select {
	case w.queue <- w.buf:
		w.buf = nil
	default:
	}
	return true
}
