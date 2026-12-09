package pipeline

import (
	"context"
	"errors"
	"io"

	"github.com/donkeywon/golib/errs"
)

type copyWorker struct {
	BaseWorker

	bufSize int
}

func NewCopyWorker(bufSize int) Worker {
	return &copyWorker{
		bufSize: bufSize,
	}
}

func (c *copyWorker) Run(ctx context.Context) (err error) {
	if c.bufSize <= 0 {
		c.bufSize = 32 * 1024
	}
	bs := make([]byte, c.bufSize)

	done := make(chan struct{})
	abortedCh := make(chan bool, 1)
	go func() {
		select {
		case <-ctx.Done():
			c.abort()
			abortedCh <- true
		case <-done:
			abortedCh <- false
		}
	}()

	defer func() {
		close(done)
		aborted := <-abortedCh

		closeErr := c.Close(aborted || err != nil)
		if closeErr != nil {
			err = errors.Join(err, errs.Wrap(closeErr, "close failed"))
		}
	}()

	_, err = io.CopyBuffer(c.Writer(), c.Reader(), bs)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return errs.Wrap(err, "copy canceled")
		}
		return errs.Wrap(err, "copy failed")
	}

	return nil
}
