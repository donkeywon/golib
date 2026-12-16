package pipeline

import (
	"context"
	"io"
	"time"
)

// Worker is a single pipeline stage: it reads from r and writes to w until done or
// until ctx is canceled.
type Worker interface {
	Run(ctx context.Context, r io.Reader, w io.Writer) error
}

// WorkerFunc adapts a plain function to Worker.
type WorkerFunc func(ctx context.Context, r io.Reader, w io.Writer) error

func (f WorkerFunc) Run(ctx context.Context, r io.Reader, w io.Writer) error {
	return f(ctx, r, w)
}

// ZeroCopyWorker marks a worker whose stdin/stdout can be connected with [os.Pipe].
type ZeroCopyWorker interface {
	SupportZeroCopy() bool
}

// AbortDelayer lets a worker delay the forced close of its I/O after cancellation.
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
