package aio

import (
	"io"
	"sync"
	"time"

	"github.com/donkeywon/golib/errs"
)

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

	closeOnce sync.Once
}

func NewAsyncWriter(w io.Writer, opts ...Option) *AsyncWriter {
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

func (w *AsyncWriter) Close() error {
	var err error
	w.closeOnce.Do(func() {
		close(w.closedCh)

		w.mu.Lock()
		if w.deadlineTimer != nil {
			w.deadlineTimer.Stop()
		}
		buf := w.buf
		w.buf = nil
		started := w.started
		w.mu.Unlock()

		if started && len(buf) > 0 && !w.asyncWriteErr.Has() {
			w.queue <- buf
		}
		close(w.queue)

		if started {
			<-w.asyncWriteDone
		}

		err = w.asyncWriteErr.LoadOnce()
	})
	return err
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
		if w.asyncWriteErr.Has() {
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
