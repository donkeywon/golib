package pipeline

import (
	"bufio"
	"io"
	"slices"

	"github.com/donkeywon/golib/aio"
)

type ReaderWrapFunc func(io.Reader) io.Reader

type WriterWrapFunc func(io.Writer) io.Writer

type sideCloser interface {
	closeSides(force bool) error
}

type teeReaderWrapper struct {
	tr    io.Reader
	sides []io.Writer
}

func (t *teeReaderWrapper) Read(p []byte) (int, error) {
	return t.tr.Read(p)
}

func (t *teeReaderWrapper) closeSides(force bool) error {
	return closeWriters(t.sides, force)
}

type multiWriteWrapper struct {
	mw    io.Writer
	sides []io.Writer
}

func (m *multiWriteWrapper) Write(p []byte) (int, error) {
	return m.mw.Write(p)
}

func (m *multiWriteWrapper) WriteString(s string) (int, error) {
	return io.WriteString(m.mw, s)
}

func (m *multiWriteWrapper) closeSides(force bool) error {
	return closeWriters(m.sides, force)
}

func BufRead(size int) ReaderWrapFunc {
	return func(r io.Reader) io.Reader {
		return bufio.NewReaderSize(r, size)
	}
}

func BufWrite(size int) WriterWrapFunc {
	return func(w io.Writer) io.Writer {
		return bufio.NewWriterSize(w, size)
	}
}

func AsyncWrite(opts ...aio.Option) WriterWrapFunc {
	return func(w io.Writer) io.Writer {
		return aio.NewAsyncWriter(w, opts...)
	}
}

func Tee(w ...io.Writer) ReaderWrapFunc {
	if len(w) == 0 {
		panic("empty tee")
	}
	sides := slices.Clone(w)
	return func(r io.Reader) io.Reader {
		return &teeReaderWrapper{
			tr:    io.TeeReader(r, io.MultiWriter(sides...)),
			sides: sides,
		}
	}
}

func MultiWrite(ws ...io.Writer) WriterWrapFunc {
	if len(ws) == 0 {
		panic("empty multi write")
	}
	sides := slices.Clone(ws)
	return func(w io.Writer) io.Writer {
		wss := make([]io.Writer, 0, len(sides)+1)
		wss = append(wss, w)
		wss = append(wss, sides...)
		return &multiWriteWrapper{
			mw:    io.MultiWriter(wss...),
			sides: sides,
		}
	}
}
