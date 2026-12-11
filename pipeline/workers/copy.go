package workers

import (
	"context"
	"errors"
	"io"

	"github.com/donkeywon/golib/errs"
	"github.com/donkeywon/golib/pipeline"
	"github.com/donkeywon/golib/util/reflects"
)

var _ pipeline.Worker = (*Copy)(nil)

type Copy struct {
	bufSize int
}

func NewCopy(bufSize int) *Copy {
	return &Copy{
		bufSize: bufSize,
	}
}

func (c *Copy) Run(ctx context.Context, r io.Reader, w io.Writer) error {
	if reflects.IsNil(r) || reflects.IsNil(w) {
		return errs.New("copy worker requires both reader and writer")
	}
	if err := ctx.Err(); err != nil {
		return errs.Wrap(err, "copy canceled")
	}

	var err error
	if c.bufSize <= 0 || hasDirectCopy(r, w) {
		_, err = io.Copy(w, r)
	} else {
		_, err = io.CopyBuffer(w, r, make([]byte, c.bufSize))
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return errs.Wrap(err, "copy canceled")
		}
		return errs.Wrap(err, "copy failed")
	}
	return nil
}

func hasDirectCopy(r io.Reader, w io.Writer) bool {
	if _, ok := r.(io.WriterTo); ok {
		return true
	}
	_, ok := w.(io.ReaderFrom)
	return ok
}
