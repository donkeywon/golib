package tail

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/donkeywon/golib/errs"
	"github.com/fsnotify/fsnotify"
)

var (
	ErrFileRemoved = errors.New("file removed")
	ErrFileRenamed = errors.New("file renamed")
	ErrTailDir     = errors.New("tail dir")
)

type Option func(*Reader)

func Offset(n int64) Option {
	return func(r *Reader) {
		if n >= 0 {
			r.offset.Store(n)
		}
	}
}

func WithWatcher(w *Watcher) Option {
	return func(r *Reader) {
		if w != nil {
			r.watcher = w
		}
	}
}

func PollInterval(d time.Duration) Option {
	return func(r *Reader) {
		if d > 0 {
			r.pollInterval = d
		}
	}
}

type Reader struct {
	file         *os.File
	ownWatcher   bool
	watcher      *Watcher
	sub          *Subscription
	pollInterval time.Duration
	pollTimer    *time.Timer
	closed       chan struct{}
	offset       atomic.Int64
	pendingErr   error

	closeOnceFunc func() error
}

func NewReader(path string, opts ...Option) (*Reader, error) {
	r := &Reader{
		closed: make(chan struct{}),
	}
	for _, opt := range opts {
		opt(r)
	}

	r.closeOnceFunc = sync.OnceValue(func() error {
		allErr := make([]error, 0, 3)
		close(r.closed)
		if r.sub != nil {
			allErr = append(allErr, r.sub.Close())
		}
		if r.file != nil {
			allErr = append(allErr, r.file.Close())
		}
		if r.ownWatcher && r.watcher != nil {
			allErr = append(allErr, r.watcher.Close())
		}
		return errors.Join(allErr...)
	})

	var err error
	r.file, err = os.Open(path)
	if err != nil {
		return nil, err
	}

	fi, err := r.file.Stat()
	if err != nil {
		return nil, r.closeWithErr(err)
	}
	if fi.IsDir() {
		return nil, r.closeWithErr(ErrTailDir)
	}

	watchPath, err := canonicalPath(path)
	if err != nil {
		return nil, r.closeWithErr(errs.Wrap(err, "resolve path failed"))
	}

	if off := r.offset.Load(); off > 0 {
		_, err = r.file.Seek(off, io.SeekStart)
		if err != nil {
			return nil, r.closeWithErr(errs.Wrap(err, "file seek failed"))
		}
	}

	if r.watcher == nil {
		r.watcher, err = NewWatcher()
		if err != nil {
			return nil, r.closeWithErr(errs.Wrap(err, "create notify watcher failed"))
		}
		r.ownWatcher = true
	}

	r.sub, err = r.watcher.subscribe(watchPath, readerWatchOps)
	if err != nil {
		return nil, r.closeWithErr(errs.Wrapf(err, "watch failed: %s", watchPath))
	}

	return r, nil
}

func canonicalPath(path string) (string, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if realPath, err := filepath.EvalSymlinks(absPath); err == nil {
		return realPath, nil
	}
	return absPath, nil
}

func (r *Reader) Read(p []byte) (nr int, err error) {
	select {
	case <-r.closed:
		return 0, io.EOF
	default:
	}
	if len(p) == 0 {
		return 0, nil
	}

	for {
		nr, err = r.read(p)
		if err != nil {
			return nr, err
		}
		if nr > 0 {
			return nr, nil
		}

		truncated, err := r.resetOffsetIfTruncated()
		if err != nil {
			return 0, err
		}
		if truncated {
			continue
		}

		if r.pendingErr != nil {
			err = r.pendingErr
			r.pendingErr = nil
			return 0, err
		}

		op, timedOut, err := r.wait()
		if err != nil {
			if errors.Is(err, ErrSubscriptionClosed) || errors.Is(err, ErrWatcherClosed) {
				return 0, io.EOF
			}
			if errors.Is(err, fsnotify.ErrEventOverflow) {
				cerr := r.checkFileLifecycle()
				if cerr != nil {
					return 0, cerr
				}
				continue
			}
			return 0, err
		}
		if timedOut {
			cerr := r.checkFileLifecycle()
			if cerr != nil {
				return 0, cerr
			}
			continue
		}
		switch {
		case op.Has(fsnotify.Remove):
			r.pendingErr = ErrFileRemoved
		case op.Has(fsnotify.Rename):
			r.pendingErr = ErrFileRenamed
		case op.Has(fsnotify.Chmod):
			cerr := r.checkFileLifecycle()
			if cerr != nil {
				return 0, cerr
			}
		}
	}
}

func (r *Reader) wait() (fsnotify.Op, bool, error) {
	if r.pollInterval <= 0 {
		op, err := r.sub.Wait(context.Background())
		return op, false, err
	}

	for {
		op, err := r.sub.Poll()
		if err != nil || op != 0 {
			return op, false, err
		}

		if r.pollTimer == nil {
			r.pollTimer = time.NewTimer(r.pollInterval)
		} else {
			r.pollTimer.Reset(r.pollInterval)
		}

		select {
		case <-r.closed:
			r.pollTimer.Stop()
			return 0, false, ErrSubscriptionClosed
		case <-r.pollTimer.C:
			return 0, true, nil
		case _, ok := <-r.sub.Notify():
			r.pollTimer.Stop()
			if !ok {
				op, err := r.sub.Poll()
				return op, false, err
			}
		}
	}
}

func (r *Reader) checkFileLifecycle() error {
	fdFi, err := r.file.Stat()
	if err != nil {
		if errors.Is(err, os.ErrClosed) {
			return io.EOF
		}
		return err
	}
	pathFi, err := os.Stat(r.sub.Path())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			r.pendingErr = ErrFileRemoved
			return nil
		}
		return err
	}
	if !os.SameFile(fdFi, pathFi) {
		r.pendingErr = ErrFileRenamed
	}
	return nil
}

func (r *Reader) resetOffsetIfTruncated() (bool, error) {
	fi, err := r.file.Stat()
	if err != nil {
		if errors.Is(err, os.ErrClosed) {
			return false, io.EOF
		}
		return false, err
	}
	if fi.Size() >= r.offset.Load() {
		return false, nil
	}
	_, err = r.file.Seek(0, io.SeekStart)
	if err != nil {
		if errors.Is(err, os.ErrClosed) {
			return false, io.EOF
		}
		return false, err
	}
	r.offset.Store(0)
	return true, nil
}

func (r *Reader) read(p []byte) (int, error) {
	nr, err := r.file.Read(p)
	if nr > 0 {
		r.offset.Add(int64(nr))
	}
	if err == nil || err == io.EOF {
		return nr, nil
	}
	if errors.Is(err, os.ErrClosed) {
		return nr, io.EOF
	}
	return nr, err
}

func (r *Reader) Close() error {
	return r.closeOnceFunc()
}

func (r *Reader) closeWithErr(err error) error {
	closeErr := r.Close()
	if closeErr != nil {
		return errors.Join(closeErr, err)
	}
	return err
}

func (r *Reader) Offset() int64 {
	return r.offset.Load()
}

func (r *Reader) File() *os.File {
	return r.file
}
