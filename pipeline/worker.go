package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"

	"github.com/donkeywon/golib/errs"
)

type Worker interface {
	Run(context.Context) error

	Writer() io.Writer
	Reader() io.Reader
	WriteToWriter(io.Writer, ...WriterWrapFunc)
	ReadFromReader(io.Reader, ...ReaderWrapFunc)
	WithWriterWrappers(...WriterWrapFunc)
	WithReaderWrappers(...ReaderWrapFunc)
	WriterWrapped() bool
	ReaderWrapped() bool
	SupportZeroCopy() bool
}

type workerCloser interface {
	Close(force bool) error
}

type BaseWorker struct {
	r io.Reader
	w io.Writer

	// onion, inner -> outer
	rs []io.Reader
	ws []io.Writer

	wwrappers []WriterWrapFunc
	rwrappers []ReaderWrapFunc

	rawReaderOnce sync.Once
	rawReaderErr  error
	rawWriterOnce sync.Once
	rawWriterErr  error

	closeOnce sync.Once
	closeErr  error
}

func (wk *BaseWorker) Init(ctx context.Context) error {
	wk.wrapWriters()
	wk.wrapReaders()
	return nil
}

func (wk *BaseWorker) Run(ctx context.Context) error {
	panic("not implemented")
}

func (wk *BaseWorker) abort() {
	_ = wk.closeRawReader(true)
	_ = wk.closeRawWriter(true)
}

func (wk *BaseWorker) Close(force bool) error {
	wk.closeOnce.Do(func() {
		if force {
			var outerRs []io.Reader
			if len(wk.rs) > 1 {
				outerRs = wk.rs[1:]
			}
			var outerWs []io.Writer
			if len(wk.ws) > 1 {
				outerWs = wk.ws[1:]
			}
			wk.closeErr = errors.Join(
				wk.closeRawReader(true),
				wk.closeRawWriter(true),
				closeReaders(outerRs, true),
				closeWriters(outerWs, true),
			)
			return
		}

		var outerRs []io.Reader
		if len(wk.rs) > 1 {
			outerRs = slices.Clone(wk.rs[1:])
			slices.Reverse(outerRs)
		}
		var outerWs []io.Writer
		if len(wk.ws) > 1 {
			outerWs = slices.Clone(wk.ws[1:])
			slices.Reverse(outerWs)
		}
		wk.closeErr = errors.Join(
			closeReaders(outerRs, false),
			wk.closeRawReader(false),
			closeWriters(outerWs, false),
			wk.closeRawWriter(false),
		)
	})
	return wk.closeErr
}

func (wk *BaseWorker) closeRawReader(force bool) error {
	wk.rawReaderOnce.Do(func() {
		if len(wk.rs) > 0 {
			wk.rawReaderErr = closeReader(wk.rs[0], force)
		} else if wk.r != nil {
			wk.rawReaderErr = closeReader(wk.r, force)
		}
	})
	return wk.rawReaderErr
}

func (wk *BaseWorker) closeRawWriter(force bool) error {
	wk.rawWriterOnce.Do(func() {
		if len(wk.ws) > 0 {
			wk.rawWriterErr = closeWriter(wk.ws[0], force)
		} else if wk.w != nil {
			wk.rawWriterErr = closeWriter(wk.w, force)
		}
	})
	return wk.rawWriterErr
}

type flusher interface {
	Flush() error
}

type flusher2 interface {
	Flush()
}

func closeWriters(ws []io.Writer, force bool) error {
	allErr := make([]error, 0, len(ws))
	for _, w := range ws {
		err := closeWriter(w, force)
		if err != nil {
			allErr = append(allErr, err)
		}
	}
	return errors.Join(allErr...)
}

func closeReaders(rs []io.Reader, force bool) error {
	allErr := make([]error, 0, len(rs))
	for _, r := range rs {
		err := closeReader(r, force)
		if err != nil {
			allErr = append(allErr, err)
		}
	}
	return errors.Join(allErr...)
}

func closeWriter(w io.Writer, force bool) (err error) {
	defer func() {
		p := recover()
		if p != nil {
			err = errs.PanicToErrWithMsg(p, fmt.Sprintf("panic on close writer: %T", w))
		}
	}()

	switch c := w.(type) {
	case sideCloser:
		return c.closeSides(force)
	case io.Closer:
		e := c.Close()
		if e != nil {
			err = errs.Wrapf(e, "close writer failed: %T", w)
		}
	case flusher:
		if !force {
			e := c.Flush()
			if e != nil {
				err = errs.Wrapf(e, "flush writer failed: %T", w)
			}
		}
	case flusher2:
		if !force {
			c.Flush()
		}
	}

	return err
}

func closeReader(r io.Reader, force bool) (err error) {
	defer func() {
		p := recover()
		if p != nil {
			err = errs.PanicToErrWithMsg(p, fmt.Sprintf("panic on close reader: %T", r))
		}
	}()

	switch c := r.(type) {
	case sideCloser:
		return c.closeSides(force)
	case io.Closer:
		e := c.Close()
		if e != nil {
			err = errs.Wrapf(e, "close reader failed: %T", r)
		}
	}
	return err
}

func (wk *BaseWorker) wrapWriters() {
	if wk.w == nil {
		return
	}
	wk.ws = append(wk.ws, wk.w)
	for _, wrapper := range wk.wwrappers {
		wk.w = wrapper(wk.w)
		wk.ws = append(wk.ws, wk.w)
	}
}

func (wk *BaseWorker) wrapReaders() {
	if wk.r == nil {
		return
	}
	wk.rs = append(wk.rs, wk.r)
	for _, wrapper := range wk.rwrappers {
		wk.r = wrapper(wk.r)
		wk.rs = append(wk.rs, wk.r)
	}
}

func (wk *BaseWorker) Writer() io.Writer {
	return wk.w
}

func (wk *BaseWorker) Reader() io.Reader {
	return wk.r
}

func (wk *BaseWorker) WriteToWriter(w io.Writer, wrappers ...WriterWrapFunc) {
	wk.w = w
	wk.wwrappers = append(wk.wwrappers, wrappers...)
}

func (wk *BaseWorker) ReadFromReader(r io.Reader, wrappers ...ReaderWrapFunc) {
	wk.r = r
	wk.rwrappers = append(wk.rwrappers, wrappers...)
}

func (wk *BaseWorker) WithWriterWrappers(wrappers ...WriterWrapFunc) {
	wk.wwrappers = append(wk.wwrappers, wrappers...)
}

func (wk *BaseWorker) WithReaderWrappers(wrappers ...ReaderWrapFunc) {
	wk.rwrappers = append(wk.rwrappers, wrappers...)
}

func (wk *BaseWorker) WriterWrapped() bool {
	return len(wk.wwrappers) > 0
}

func (wk *BaseWorker) ReaderWrapped() bool {
	return len(wk.rwrappers) > 0
}

func (wk *BaseWorker) SupportZeroCopy() bool {
	return false
}
