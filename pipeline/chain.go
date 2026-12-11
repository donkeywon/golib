package pipeline

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync"

	"github.com/donkeywon/golib/errs"
	"github.com/donkeywon/golib/util/reflects"
)

type readerChain struct {
	layers       []io.Reader // inner -> outer
	skipAbortRaw bool

	rawOnce   sync.Once
	rawErr    error
	closeOnce sync.Once
	closeErr  error
}

func newReaderChain(raw io.Reader, wrappers []ReaderWrapFunc, zeroCopy bool) *readerChain {
	if reflects.IsNil(raw) {
		return &readerChain{}
	}
	layers := make([]io.Reader, 0, 1+len(wrappers))
	layers = append(layers, raw)
	cur := raw
	for _, wrap := range wrappers {
		if wrap == nil {
			continue
		}
		cur = wrap(cur)
		layers = append(layers, cur)
	}
	_, isOSFile := raw.(*os.File)
	return &readerChain{
		layers:       layers,
		skipAbortRaw: zeroCopy && len(layers) == 1 && isOSFile,
	}
}

func (c *readerChain) reader() io.Reader {
	if len(c.layers) == 0 {
		return nil
	}
	return c.layers[len(c.layers)-1]
}

func (c *readerChain) closeRaw(force bool) error {
	if len(c.layers) == 0 {
		return nil
	}
	c.rawOnce.Do(func() {
		c.rawErr = closeReader(c.layers[0], force)
	})
	return c.rawErr
}

func (c *readerChain) abortAsync() {
	if len(c.layers) == 0 || c.skipAbortRaw {
		return
	}
	go func() { _ = c.closeRaw(true) }()
}

func (c *readerChain) close(force bool) error {
	if len(c.layers) == 0 {
		return nil
	}
	c.closeOnce.Do(func() {
		outer := c.layers[1:]
		if force {
			c.closeErr = errors.Join(c.closeRaw(true), closeReaders(outer, true))
			return
		}
		rev := slices.Clone(outer)
		slices.Reverse(rev)
		c.closeErr = errors.Join(closeReaders(rev, false), c.closeRaw(false))
	})
	return c.closeErr
}

type writerChain struct {
	layers       []io.Writer // inner -> outer
	skipAbortRaw bool

	rawOnce   sync.Once
	rawErr    error
	closeOnce sync.Once
	closeErr  error
}

func newWriterChain(raw io.Writer, wrappers []WriterWrapFunc, zeroCopy bool) *writerChain {
	if reflects.IsNil(raw) {
		return &writerChain{}
	}
	layers := make([]io.Writer, 0, 1+len(wrappers))
	layers = append(layers, raw)
	cur := raw
	for _, wrap := range wrappers {
		if wrap == nil {
			continue
		}
		cur = wrap(cur)
		layers = append(layers, cur)
	}
	_, isOSFile := raw.(*os.File)
	return &writerChain{
		layers:       layers,
		skipAbortRaw: zeroCopy && len(layers) == 1 && isOSFile,
	}
}

func (c *writerChain) writer() io.Writer {
	if len(c.layers) == 0 {
		return nil
	}
	return c.layers[len(c.layers)-1]
}

func (c *writerChain) closeRaw(force bool) error {
	if len(c.layers) == 0 {
		return nil
	}
	c.rawOnce.Do(func() {
		c.rawErr = closeWriter(c.layers[0], force)
	})
	return c.rawErr
}

func (c *writerChain) abortAsync() {
	if len(c.layers) == 0 || c.skipAbortRaw {
		return
	}
	go func() { _ = c.closeRaw(true) }()
}

func (c *writerChain) close(force bool) error {
	if len(c.layers) == 0 {
		return nil
	}
	c.closeOnce.Do(func() {
		outer := c.layers[1:]
		if force {
			c.closeErr = errors.Join(c.closeRaw(true), closeWriters(outer, true))
			return
		}
		rev := slices.Clone(outer)
		slices.Reverse(rev)
		c.closeErr = errors.Join(closeWriters(rev, false), c.closeRaw(false))
	})
	return c.closeErr
}

type flusher interface {
	Flush() error
}

type flusherNoErr interface {
	Flush()
}

func closeWriters(ws []io.Writer, force bool) error {
	if len(ws) == 0 {
		return nil
	}
	allErr := make([]error, 0, len(ws))
	for _, w := range ws {
		if err := closeWriter(w, force); err != nil {
			allErr = append(allErr, err)
		}
	}
	return errors.Join(allErr...)
}

func closeReaders(rs []io.Reader, force bool) error {
	if len(rs) == 0 {
		return nil
	}
	allErr := make([]error, 0, len(rs))
	for _, r := range rs {
		if err := closeReader(r, force); err != nil {
			allErr = append(allErr, err)
		}
	}
	return errors.Join(allErr...)
}

var closePipeWriterGraceful = func(w *io.PipeWriter) error { return w.Close() }

func closeWriter(w io.Writer, force bool) (err error) {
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
		return c.closeSides(force)
	case *io.PipeWriter:
		if force {
			_ = c.CloseWithError(io.ErrClosedPipe)
			return nil
		}
		if e := closePipeWriterGraceful(c); e != nil {
			err = errs.Wrapf(e, "close writer failed: %T", w)
		}
	case io.Closer:
		if e := c.Close(); e != nil {
			err = errs.Wrapf(e, "close writer failed: %T", w)
		}
	case flusher:
		if !force {
			if e := c.Flush(); e != nil {
				err = errs.Wrapf(e, "flush writer failed: %T", w)
			}
		}
	case flusherNoErr:
		if !force {
			c.Flush()
		}
	}
	return err
}

func closeReader(r io.Reader, force bool) (err error) {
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
		return c.closeSides(force)
	case io.Closer:
		if e := c.Close(); e != nil {
			err = errs.Wrapf(e, "close reader failed: %T", r)
		}
	}
	return err
}
