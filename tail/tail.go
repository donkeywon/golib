package tail

import (
	"errors"
	"io"
	"os"
	"sync"
	"sync/atomic"

	"github.com/donkeywon/golib/errs"
	"github.com/fsnotify/fsnotify"
)

var (
	errTailClosed = errors.New("tail closed")

	ErrFileRemoved = errors.New("file removed")
	ErrFileRenamed = errors.New("file renamed")
	ErrTailDir     = errors.New("tail dir")
)

type Option func(*Reader)

func Offset(n int64) Option {
	return func(r *Reader) {
		if n >= 0 {
			r.offset = n
		}
	}
}

type Reader struct {
	file          *os.File
	watcher       *fsnotify.Watcher
	closed        chan struct{}
	offset        int64
	closeOnceFunc func() error
}

func NewReader(path string, opts ...Option) (*Reader, error) {
	var err error

	r := &Reader{
		closed: make(chan struct{}),
	}
	for _, opt := range opts {
		opt(r)
	}

	r.closeOnceFunc = sync.OnceValue(func() error {
		allErr := make([]error, 0, 2)
		close(r.closed)
		if r.file != nil {
			allErr = append(allErr, r.file.Close())
		}
		if r.watcher != nil {
			allErr = append(allErr, r.watcher.Close())
		}
		return errors.Join(allErr...)
	})

	r.file, err = os.Open(path)
	if err != nil {
		return nil, err
	}

	fs, err := r.file.Stat()
	if err != nil {
		return nil, errs.Wrapf(err, "get file stat failed: %s", path)
	}
	if fs.IsDir() {
		return nil, ErrTailDir
	}

	if r.offset > 0 {
		_, err = r.file.Seek(r.offset, io.SeekStart)
		if err != nil {
			return nil, r.closeWithErr(errs.Wrap(err, "file seek failed"))
		}
	}

	r.watcher, err = fsnotify.NewWatcher()
	if err != nil {
		return nil, r.closeWithErr(errs.Wrap(err, "create notify watcher failed"))
	}

	err = r.watcher.Add(path)
	if err != nil {
		return nil, r.closeWithErr(errs.Wrapf(err, "watch failed: %s", path))
	}

	return r, nil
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
			if errors.Is(err, errTailClosed) {
				return 0, io.EOF
			}
			return nr, err
		}
		if nr > 0 {
			return nr, nil
		}

		truncated, err := r.resetOffsetIfTruncated()
		if err != nil {
			if errors.Is(err, errTailClosed) {
				return 0, io.EOF
			}
			return 0, err
		}
		if truncated {
			continue
		}

		err = r.wait()
		if err == nil {
			continue
		}
		if errors.Is(err, errTailClosed) {
			return 0, io.EOF
		}
		return 0, err
	}
}

func (r *Reader) resetOffsetIfTruncated() (bool, error) {
	fi, err := r.file.Stat()
	if err != nil {
		if errors.Is(err, os.ErrClosed) {
			return false, errTailClosed
		}
		return false, err
	}
	if fi.Size() >= atomic.LoadInt64(&r.offset) {
		return false, nil
	}
	_, err = r.file.Seek(0, io.SeekStart)
	if err != nil {
		if errors.Is(err, os.ErrClosed) {
			return false, errTailClosed
		}
		return false, err
	}
	atomic.StoreInt64(&r.offset, 0)
	return true, nil
}

func (r *Reader) read(p []byte) (int, error) {
	nr, err := r.file.Read(p)
	atomic.AddInt64(&r.offset, int64(nr))
	if err == nil || err == io.EOF {
		return nr, nil
	}
	if errors.Is(err, os.ErrClosed) {
		return 0, errTailClosed
	}

	return nr, err
}

func (r *Reader) Close() error {
	return r.closeOnceFunc()
}

func (r *Reader) closeWithErr(err error) error {
	return errors.Join(r.Close(), err)
}

func (r *Reader) Offset() int64 {
	return atomic.LoadInt64(&r.offset)
}

func (r *Reader) File() *os.File {
	return r.file
}

func (r *Reader) wait() error {
	for {
		select {
		case <-r.closed:
			return errTailClosed
		case e, ok := <-r.watcher.Events:
			if !ok {
				return errTailClosed
			}
			if e.Has(fsnotify.Remove) {
				return ErrFileRemoved
			}
			if e.Has(fsnotify.Rename) {
				return ErrFileRenamed
			}
			if e.Has(fsnotify.Write) {
				return nil
			}
		case err, ok := <-r.watcher.Errors:
			if !ok {
				return errTailClosed
			}
			return errs.Wrap(err, "watcher error occurred")
		}
	}
}
