package tail

import (
	"context"
	"errors"
	"path/filepath"
	"sync"

	"github.com/donkeywon/golib/errs"
	"github.com/fsnotify/fsnotify"
)

var (
	ErrWatcherClosed      = errors.New("tail watcher closed")
	ErrSubscriptionClosed = errors.New("tail subscription closed")
)

const (
	allWatchOps    = fsnotify.Create | fsnotify.Write | fsnotify.Remove | fsnotify.Rename | fsnotify.Chmod
	readerWatchOps = fsnotify.Write | fsnotify.Remove | fsnotify.Rename | fsnotify.Chmod
)

var (
	newFsnotifyWatcher         = fsnotify.NewWatcher
	newBufferedFsnotifyWatcher = fsnotify.NewBufferedWatcher
)

type WatcherOption func(*Watcher)

func Buffer(n uint) WatcherOption {
	return func(w *Watcher) {
		w.bufSize = n
	}
}

type Watcher struct {
	bufSize   uint
	fw        *fsnotify.Watcher
	events    <-chan fsnotify.Event
	errs      <-chan error
	mu        sync.Mutex
	subs      map[string]map[*Subscription]struct{}
	closed    bool
	done      chan struct{}
	closeOnce func() error
}

func NewWatcher(opts ...WatcherOption) (*Watcher, error) {
	w := &Watcher{
		subs: make(map[string]map[*Subscription]struct{}),
		done: make(chan struct{}),
	}
	for _, opt := range opts {
		opt(w)
	}

	var (
		fw  *fsnotify.Watcher
		err error
	)
	if w.bufSize > 0 {
		fw, err = newBufferedFsnotifyWatcher(w.bufSize)
	} else {
		fw, err = newFsnotifyWatcher()
	}
	if err != nil {
		return nil, err
	}
	w.fw = fw
	w.events = fw.Events
	w.errs = fw.Errors

	w.closeOnce = sync.OnceValue(func() error {
		w.mu.Lock()
		w.closed = true
		w.mu.Unlock()

		err := w.fw.Close()
		<-w.done
		return err
	})

	go w.loop()
	return w, nil
}

func (w *Watcher) Subscribe(path string, ops ...fsnotify.Op) (*Subscription, error) {
	watchPath, err := canonicalPath(path)
	if err != nil {
		return nil, errs.Wrap(err, "resolve path failed")
	}
	return w.subscribe(watchPath, combineOps(ops))
}

func (w *Watcher) SubscribeReader(path string, opts ...Option) (*Reader, error) {
	allOpts := make([]Option, 0, len(opts)+1)
	allOpts = append(allOpts, opts...)
	allOpts = append(allOpts, WithWatcher(w))
	return NewReader(path, allOpts...)
}

func (w *Watcher) Close() error {
	return w.closeOnce()
}

func (w *Watcher) loop() {
	defer func() {
		w.mu.Lock()
		w.closed = true
		for _, subs := range w.subs {
			for sub := range subs {
				sub.markClosed(ErrWatcherClosed)
			}
		}
		clear(w.subs)
		w.mu.Unlock()
		close(w.done)
	}()

	for {
		select {
		case e, ok := <-w.events:
			if !ok {
				return
			}
			w.dispatch(e)
		case err, ok := <-w.errs:
			if !ok {
				return
			}
			w.dispatchErr(err)
		}
	}
}

func (w *Watcher) dispatch(e fsnotify.Event) {
	if e.Op == 0 {
		return
	}

	name := filepath.Clean(e.Name)

	w.mu.Lock()
	defer w.mu.Unlock()

	for sub := range w.subs[name] {
		op := e.Op & sub.mask
		if op != 0 {
			sub.pushOp(op)
		}
	}
	dir := filepath.Dir(name)
	if dir != name {
		for sub := range w.subs[dir] {
			op := e.Op & sub.mask
			if op != 0 {
				sub.pushOp(op)
			}
		}
	}
}

func (w *Watcher) dispatchErr(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	for _, subs := range w.subs {
		for sub := range subs {
			sub.pushErr(err)
		}
	}
}

func (w *Watcher) subscribe(watchPath string, mask fsnotify.Op) (*Subscription, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return nil, ErrWatcherClosed
	}

	err := w.fw.Add(watchPath)
	if err != nil {
		return nil, err
	}

	sub := &Subscription{
		w:      w,
		path:   watchPath,
		mask:   mask,
		notify: make(chan struct{}, 1),
	}
	sub.closeOnce = sync.OnceValue(func() error {
		err := w.unsubscribe(sub)
		sub.markClosed(ErrSubscriptionClosed)
		return err
	})

	if w.subs[watchPath] == nil {
		w.subs[watchPath] = make(map[*Subscription]struct{})
	}
	w.subs[watchPath][sub] = struct{}{}
	return sub, nil
}

func (w *Watcher) unsubscribe(sub *Subscription) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	subs := w.subs[sub.path]
	delete(subs, sub)
	if len(subs) > 0 {
		return nil
	}
	delete(w.subs, sub.path)

	if w.closed {
		return nil
	}
	err := w.fw.Remove(sub.path)
	if errors.Is(err, fsnotify.ErrNonExistentWatch) || errors.Is(err, fsnotify.ErrClosed) {
		return nil
	}
	return err
}

func combineOps(ops []fsnotify.Op) fsnotify.Op {
	var mask fsnotify.Op
	for _, op := range ops {
		mask |= op
	}
	if mask == 0 {
		return allWatchOps
	}
	return mask
}

type Subscription struct {
	w         *Watcher
	path      string
	mask      fsnotify.Op
	notify    chan struct{}
	closeOnce func() error

	mu       sync.Mutex
	ops      fsnotify.Op
	err      error
	closed   bool
	closeErr error
}

func (s *Subscription) Path() string {
	return s.path
}

func (s *Subscription) Notify() <-chan struct{} {
	return s.notify
}

func (s *Subscription) Poll() (fsnotify.Op, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed && errors.Is(s.closeErr, ErrSubscriptionClosed) {
		return 0, ErrSubscriptionClosed
	}
	if s.err != nil {
		err := s.err
		s.err = nil
		if s.ops != 0 && !s.closed {
			s.signalLocked()
		}
		return 0, errs.Wrap(err, "watcher error occurred")
	}
	if s.ops != 0 {
		op := s.ops
		s.ops = 0
		return op, nil
	}
	if s.closed {
		return 0, s.closeErr
	}
	return 0, nil
}

func (s *Subscription) Wait(ctx context.Context) (fsnotify.Op, error) {
	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}

	for {
		op, err := s.Poll()
		if err != nil || op != 0 {
			return op, err
		}

		select {
		case <-ctxDone:
			return 0, ctx.Err()
		case _, ok := <-s.notify:
			if !ok {
				return s.Poll()
			}
		}
	}
}

func (s *Subscription) Close() error {
	return s.closeOnce()
}

func (s *Subscription) signalLocked() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *Subscription) pushOp(op fsnotify.Op) {
	s.mu.Lock()
	if !s.closed {
		s.ops |= op
		s.signalLocked()
	}
	s.mu.Unlock()
}

func (s *Subscription) pushErr(err error) {
	s.mu.Lock()
	if !s.closed {
		if s.err == nil {
			s.err = err
		}
		s.signalLocked()
	}
	s.mu.Unlock()
}

func (s *Subscription) markClosed(reason error) {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		s.closeErr = reason
		close(s.notify)
	}
	s.mu.Unlock()
}
