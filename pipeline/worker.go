package pipeline

import (
	"context"
	"io"
	"time"
)

type Worker interface {
	Run(ctx context.Context, r io.Reader, w io.Writer) error
}

type WorkerFunc func(ctx context.Context, r io.Reader, w io.Writer) error

func (f WorkerFunc) Run(ctx context.Context, r io.Reader, w io.Writer) error {
	return f(ctx, r, w)
}

type ZeroCopyWorker interface {
	SupportZeroCopy() bool
}

type AbortDelayer interface {
	AbortDelay() time.Duration
}

func isZeroCopy(w Worker) bool {
	zc, ok := w.(ZeroCopyWorker)
	return ok && zc.SupportZeroCopy()
}

func workerAbortDelay(w Worker) time.Duration {
	ad, ok := w.(AbortDelayer)
	if !ok {
		return 0
	}
	return max(ad.AbortDelay(), 0)
}
