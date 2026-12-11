package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/donkeywon/golib/errs"
	"github.com/donkeywon/golib/util/reflects"
)

type stage struct {
	worker    Worker
	rWrappers []ReaderWrapFunc
	wWrappers []WriterWrapFunc
}

type Pipeline struct {
	src         io.Reader
	srcWrappers []ReaderWrapFunc
	dst         io.Writer
	dstWrappers []WriterWrapFunc
	stages      []stage
}

func New() *Pipeline {
	return &Pipeline{}
}

func (p *Pipeline) From(r io.Reader, wrappers ...ReaderWrapFunc) *Pipeline {
	p.src = r
	p.srcWrappers = slices.Clone(wrappers)
	return p
}

func (p *Pipeline) Stage(w Worker, opts ...StageOption) *Pipeline {
	if reflects.IsNil(w) {
		panic("nil worker")
	}
	st := stage{worker: w}
	for _, opt := range opts {
		if opt != nil {
			opt(&st)
		}
	}
	p.stages = append(p.stages, st)
	return p
}

func (p *Pipeline) To(w io.Writer, wrappers ...WriterWrapFunc) *Pipeline {
	p.dst = w
	p.dstWrappers = slices.Clone(wrappers)
	return p
}

func (p *Pipeline) Run(ctx context.Context) error {
	if len(p.stages) == 0 {
		panic("no stages")
	}
	if err := ctx.Err(); err != nil {
		if closeErr := closeSetupOnErr(nil, p.src, p.dst); closeErr != nil {
			return errors.Join(err, errs.Wrap(closeErr, "close failed"))
		}
		return err
	}

	n := len(p.stages)
	inRaw := make([]io.Reader, n)
	outRaw := make([]io.Writer, n)
	inRaw[0] = p.src
	outRaw[n-1] = p.dst

	var osPipes []io.Closer
	for i := range n - 1 {
		if useOSPipe(&p.stages[i], &p.stages[i+1]) {
			pr, pw, err := createOSPipe()
			if err != nil {
				if closeErr := closeSetupOnErr(osPipes, p.src, p.dst); closeErr != nil {
					return errors.Join(errs.Wrap(err, "create os pipe failed"), errs.Wrap(closeErr, "close failed"))
				}
				return errs.Wrap(err, "create os pipe failed")
			}
			osPipes = append(osPipes, pr, pw)
			outRaw[i], inRaw[i+1] = pw, pr
		} else {
			pr, pw := io.Pipe()
			outRaw[i], inRaw[i+1] = pw, pr
		}
	}

	inChains := make([]*readerChain, n)
	outChains := make([]*writerChain, n)
	for i := range n {
		rWraps := p.stages[i].rWrappers
		if i == 0 && len(p.srcWrappers) > 0 {
			rWraps = concatSlice(p.srcWrappers, rWraps)
		}
		wWraps := p.stages[i].wWrappers
		if i == n-1 && len(p.dstWrappers) > 0 {
			wWraps = concatSlice(p.dstWrappers, wWraps)
		}
		zc := isZeroCopy(p.stages[i].worker)
		inChains[i] = newReaderChain(inRaw[i], rWraps, zc)
		outChains[i] = newWriterChain(outRaw[i], wWraps, zc)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	allErr := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			allErr[i] = runStage(runCtx, cancel, i, p.stages[i].worker, inChains[i], outChains[i])
		})
	}
	wg.Wait()
	return errors.Join(allErr...)
}

func runStage(runCtx context.Context, cancel context.CancelFunc, idx int, w Worker, in *readerChain, out *writerChain) error {
	var (
		mu       sync.Mutex
		finished bool
		aborted  bool
		delayT   *time.Timer
	)
	doAbort := func() {
		mu.Lock()
		if finished || aborted {
			mu.Unlock()
			return
		}
		aborted = true
		mu.Unlock()
		in.abortAsync()
		out.abortAsync()
	}

	stopAfter := context.AfterFunc(runCtx, func() {
		delay := workerAbortDelay(w)
		if delay <= 0 {
			doAbort()
			return
		}
		mu.Lock()
		if !finished {
			delayT = time.AfterFunc(delay, doAbort)
		}
		mu.Unlock()
	})

	finishGuard := func() bool {
		mu.Lock()
		finished = true
		wasAborted := aborted
		if delayT != nil {
			delayT.Stop()
		}
		mu.Unlock()
		stopAfter()
		return wasAborted
	}

	var (
		runErr   error
		panicked bool
	)
	func() {
		defer func() {
			if p := recover(); p != nil {
				panicked = true
				runErr = errs.PanicToErrWithMsg(p, fmt.Sprintf("panic on run worker: %T(%d)", w, idx))
			}
		}()
		runErr = w.Run(runCtx, in.reader(), out.writer())
	}()

	if runErr != nil || runCtx.Err() != nil {
		cancel()
		finishGuard()
		if runErr == nil {
			runErr = runCtx.Err()
		} else if !panicked {
			runErr = errs.Wrapf(runErr, "pipeline worker failed: %T(%d)", w, idx)
		}
		if closeErr := errors.Join(in.close(true), out.close(true)); closeErr != nil {
			return errors.Join(runErr, errs.Wrap(closeErr, "close failed"))
		}
		return runErr
	}

	inErr := in.close(false)
	if inErr != nil || runCtx.Err() != nil {
		cancel()
		finishGuard()
		outErr := out.close(true)
		closeErr := errors.Join(inErr, outErr)
		if inErr == nil && runCtx.Err() != nil {
			if closeErr != nil {
				return errors.Join(runCtx.Err(), errs.Wrap(closeErr, "close failed"))
			}
			return runCtx.Err()
		}
		return errs.Wrap(closeErr, "close failed")
	}

	outErr := out.close(false)
	wasAborted := finishGuard()
	if outErr != nil {
		cancel()
		return errs.Wrap(outErr, "close failed")
	}
	if wasAborted || runCtx.Err() != nil {
		return runCtx.Err()
	}
	return nil
}

var (
	createOSPipe         = os.Pipe
	osPipeNeedsBothSides = runtime.GOOS == "windows"
)

func useOSPipe(upstream, downstream *stage) bool {
	upZC := isZeroCopy(upstream.worker) && len(upstream.wWrappers) == 0
	downZC := isZeroCopy(downstream.worker) && len(downstream.rWrappers) == 0
	if osPipeNeedsBothSides {
		return upZC && downZC
	}
	return upZC || downZC
}

func concatSlice[T any](a, b []T) []T {
	out := make([]T, 0, len(a)+len(b))
	out = append(out, a...)
	out = append(out, b...)
	return out
}

func closeSetupOnErr(osPipes []io.Closer, src io.Reader, dst io.Writer) error {
	allErr := make([]error, 0, len(osPipes)+2)
	for _, c := range osPipes {
		if err := c.Close(); err != nil {
			allErr = append(allErr, err)
		}
	}
	if err := closeReader(src, true); err != nil {
		allErr = append(allErr, err)
	}
	if err := closeWriter(dst, true); err != nil {
		allErr = append(allErr, err)
	}
	return errors.Join(allErr...)
}
