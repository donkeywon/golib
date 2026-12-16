package pipeline

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/donkeywon/golib/errs"
	"github.com/donkeywon/golib/util/reflects"
)

type chainLayer[T any] struct {
	v    T
	once sync.Once
	err  error
}

type ioChain[T any] struct {
	layers       []chainLayer[T] // inner -> outer
	closeFn      func(T, error) error
	skipAbortRaw bool
}

func newIOChain[T any, W ~func(T) T](raw T, wrappers []W, zeroCopy bool, closeFn func(T, error) error) *ioChain[T] {
	if reflects.IsNil(raw) {
		return &ioChain[T]{closeFn: closeFn}
	}
	layers := make([]chainLayer[T], 0, 1+len(wrappers))
	layers = append(layers, chainLayer[T]{v: raw})
	cur := raw
	for _, wrap := range wrappers {
		if wrap == nil {
			continue
		}
		cur = wrap(cur)
		layers = append(layers, chainLayer[T]{v: cur})
	}
	_, isOSFile := any(raw).(*os.File)
	return &ioChain[T]{
		layers:       layers,
		closeFn:      closeFn,
		skipAbortRaw: zeroCopy && len(layers) == 1 && isOSFile,
	}
}

func (c *ioChain[T]) outer() T {
	if len(c.layers) == 0 {
		var zero T
		return zero
	}
	return c.layers[len(c.layers)-1].v
}

func (c *ioChain[T]) closeLayer(i int, cause error) error {
	l := &c.layers[i]
	l.once.Do(func() {
		l.err = c.closeFn(l.v, cause)
	})
	return l.err
}

func (c *ioChain[T]) abortAsync(cause error) {
	if len(c.layers) == 0 || c.skipAbortRaw {
		return
	}
	if cause == nil {
		cause = errAborted
	}
	go func() {
		for i := range c.layers {
			_ = c.closeLayer(i, cause)
		}
	}()
}

func (c *ioChain[T]) close(cause error) error {
	if len(c.layers) == 0 {
		return nil
	}
	allErr := make([]error, 0, len(c.layers))
	if cause != nil {
		for i := range c.layers {
			if err := c.closeLayer(i, cause); err != nil {
				allErr = append(allErr, err)
			}
		}
		return errors.Join(allErr...)
	}
	for i := len(c.layers) - 1; i >= 0; i-- {
		if err := c.closeLayer(i, nil); err != nil {
			allErr = append(allErr, err)
		}
	}
	return errors.Join(allErr...)
}

type flusher interface {
	Flush() error
}

type flusherNoErr interface {
	Flush()
}

type closeWithError interface {
	io.Closer
	CloseWithError(error) error
}

var errAborted = errors.New("pipeline aborted")

func closeWriters(ws []io.Writer, cause error) error {
	if len(ws) == 0 {
		return nil
	}
	allErr := make([]error, 0, len(ws))
	for _, w := range ws {
		if err := closeWriter(w, cause); err != nil {
			allErr = append(allErr, err)
		}
	}
	return errors.Join(allErr...)
}

func closeReaders(rs []io.Reader, cause error) error {
	if len(rs) == 0 {
		return nil
	}
	allErr := make([]error, 0, len(rs))
	for _, r := range rs {
		if err := closeReader(r, cause); err != nil {
			allErr = append(allErr, err)
		}
	}
	return errors.Join(allErr...)
}

func closeWriter(w io.Writer, cause error) (err error) {
	if reflects.IsNil(w) {
		return nil
	}
	defer func() {
		if p := recover(); p != nil {
			err = errs.PanicToErrWithMsg(p, fmt.Sprintf("panic on close writer: %T", w))
		}
	}()

	switch c := w.(type) {
	case sideCloser:
		return c.closeSides(cause)
	case closeWithError:
		var e error
		if cause != nil {
			e = c.CloseWithError(cause)
		} else {
			e = c.Close()
		}
		if e != nil {
			err = errs.Wrapf(e, "close writer failed: %T", w)
		}
	case io.Closer:
		if e := c.Close(); e != nil {
			err = errs.Wrapf(e, "close writer failed: %T", w)
		}
	case flusher:
		if cause == nil {
			if e := c.Flush(); e != nil {
				err = errs.Wrapf(e, "flush writer failed: %T", w)
			}
		}
	case flusherNoErr:
		if cause == nil {
			c.Flush()
		}
	}
	return err
}

func closeReader(r io.Reader, cause error) (err error) {
	if reflects.IsNil(r) {
		return nil
	}
	defer func() {
		if p := recover(); p != nil {
			err = errs.PanicToErrWithMsg(p, fmt.Sprintf("panic on close reader: %T", r))
		}
	}()

	switch c := r.(type) {
	case sideCloser:
		return c.closeSides(cause)
	case closeWithError:
		var e error
		if cause != nil {
			e = c.CloseWithError(cause)
		} else {
			e = c.Close()
		}
		if e != nil {
			err = errs.Wrapf(e, "close reader failed: %T", r)
		}
	case io.Closer:
		if e := c.Close(); e != nil {
			err = errs.Wrapf(e, "close reader failed: %T", r)
		}
	}
	return err
}
