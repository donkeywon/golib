package pipeline

import (
	"bufio"
	"io"
	"slices"

	"github.com/donkeywon/golib/aio"
	"github.com/donkeywon/golib/util/reflects"
)

type ReaderWrapFunc func(io.Reader) io.Reader

type WriterWrapFunc func(io.Writer) io.Writer

type StageOption func(*stage)

func WrapReader(wrappers ...ReaderWrapFunc) StageOption {
	return func(s *stage) {
		s.rWrappers = append(s.rWrappers, wrappers...)
	}
}

func WrapWriter(wrappers ...WriterWrapFunc) StageOption {
	return func(s *stage) {
		s.wWrappers = append(s.wWrappers, wrappers...)
	}
}

type sideCloser interface {
	closeSides(cause error) error
}

type teeReaderWrapper struct {
	tr    io.Reader
	sides []io.Writer
}

func (t *teeReaderWrapper) Read(p []byte) (int, error) {
	return t.tr.Read(p)
}

func (t *teeReaderWrapper) closeSides(cause error) error {
	return closeWriters(t.sides, cause)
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

func (m *multiWriteWrapper) closeSides(cause error) error {
	return closeWriters(m.sides, cause)
}

// BufRead wraps the reader with a [bufio.Reader] of the given size.
func BufRead(size int) ReaderWrapFunc {
	return func(r io.Reader) io.Reader {
		return bufio.NewReaderSize(r, size)
	}
}

// BufWrite wraps the writer with a [bufio.Writer] of the given size.
func BufWrite(size int) WriterWrapFunc {
	return func(w io.Writer) io.Writer {
		return bufio.NewWriterSize(w, size)
	}
}

// AsyncWrite wraps the writer in an aio.AsyncWriter.
func AsyncWrite(opts ...aio.Option) WriterWrapFunc {
	return func(w io.Writer) io.Writer {
		return aio.NewAsyncWriter(w, opts...)
	}
}

// Tee copies everything read into the given writers as well.
func Tee(ws ...io.Writer) ReaderWrapFunc {
	if len(ws) == 0 {
		panic("empty tee")
	}
	for _, w := range ws {
		if reflects.IsNil(w) {
			panic("nil tee writer")
		}
	}
	sides := slices.Clone(ws)
	return func(r io.Reader) io.Reader {
		side := sides[0]
		if len(sides) > 1 {
			side = io.MultiWriter(sides...)
		}
		return &teeReaderWrapper{
			tr:    io.TeeReader(r, side),
			sides: sides,
		}
	}
}

// MultiWrite writes to the pipeline output and to every given writer.
func MultiWrite(ws ...io.Writer) WriterWrapFunc {
	if len(ws) == 0 {
		panic("empty multi write")
	}
	for _, w := range ws {
		if reflects.IsNil(w) {
			panic("nil multi writer")
		}
	}
	sides := slices.Clone(ws)
	return func(w io.Writer) io.Writer {
		all := make([]io.Writer, 0, len(sides)+1)
		all = append(all, w)
		all = append(all, sides...)
		return &multiWriteWrapper{
			mw:    io.MultiWriter(all...),
			sides: sides,
		}
	}
}
