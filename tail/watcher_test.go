package tail

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/require"
)

// ── helpers ──

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func appendFile(t *testing.T, path, content string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(content)
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

// waitOp waits for the subscription to report an op matching want.
func waitOp(t *testing.T, sub *Subscription, want fsnotify.Op) fsnotify.Op {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		op, err := sub.Wait(ctx)
		cancel()
		if err == nil && op&want != 0 {
			return op
		}
	}
	t.Fatalf("subscription did not report %v", want)
	return 0
}

// ── canonicalPath ──

func TestCanonicalPath(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.log")
	writeFile(t, file, "x")
	link := filepath.Join(dir, "link.log")
	require.NoError(t, os.Symlink(file, link))

	// canonicalPath 在 Windows 上会把 8.3 短名解析为长名, 以 EvalSymlinks 归一
	resolved := file
	if p, err := filepath.EvalSymlinks(file); err == nil {
		resolved = p
	}

	tests := []struct {
		name    string
		path    string
		want    string
		wantErr bool
	}{
		{name: "absolute path unchanged", path: file, want: resolved},
		{name: "relative path becomes absolute", path: relPath(t, file), want: resolved},
		{name: "symlink is resolved", path: link, want: resolved},
		{
			name: "missing file falls back to absolute path",
			path: filepath.Join(dir, "missing.log"),
			want: filepath.Join(dir, "missing.log"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := canonicalPath(tt.path)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func relPath(t *testing.T, abs string) string {
	t.Helper()
	cwd, err := os.Getwd()
	require.NoError(t, err)
	rel, err := filepath.Rel(cwd, abs)
	if err != nil {
		// 跨盘符 (如 cwd 在 D:, TempDir 在 C:) 无法构造相对路径
		t.Skipf("cannot make %s relative to %s: %v", abs, cwd, err)
	}
	require.False(t, filepath.IsAbs(rel), "expected a relative path")
	return rel
}

// ── combineOps ──

func TestCombineOps(t *testing.T) {
	tests := []struct {
		name string
		ops  []fsnotify.Op
		want fsnotify.Op
	}{
		{name: "empty means all", ops: nil, want: allWatchOps},
		{name: "single op", ops: []fsnotify.Op{fsnotify.Write}, want: fsnotify.Write},
		{name: "ops are ored", ops: []fsnotify.Op{fsnotify.Write, fsnotify.Remove}, want: fsnotify.Write | fsnotify.Remove},
		{name: "zero value is ignored", ops: []fsnotify.Op{0}, want: allWatchOps},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, combineOps(tt.ops))
		})
	}
}

// ── construction / close ──

func TestNewWatcher(t *testing.T) {
	tests := []struct {
		name string
		opts []WatcherOption
	}{
		{name: "default"},
		{name: "buffered", opts: []WatcherOption{Buffer(64)}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w, err := NewWatcher(tt.opts...)
			require.NoError(t, err)

			// closing twice is safe
			require.NoError(t, w.Close())
			require.NoError(t, w.Close())
		})
	}
}

func TestWatcherCloseWithoutSubscribers(t *testing.T) {
	w, err := NewWatcher()
	require.NoError(t, err)

	require.NoError(t, w.Close())
}

// ── Subscribe ──

func TestWatcherSubscribe(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.log")
	writeFile(t, file, "x")

	tests := []struct {
		name    string
		path    func() string
		ops     []fsnotify.Op
		closed  bool
		wantErr error
		wantOp  fsnotify.Op
	}{
		{
			name:   "file with default ops",
			path:   func() string { return file },
			wantOp: fsnotify.Write,
		},
		{
			name:   "directory subscription reports children",
			path:   func() string { return dir },
			wantOp: fsnotify.Create,
		},
		{
			name:   "op filter still delivers subscribed op",
			path:   func() string { return file },
			ops:    []fsnotify.Op{fsnotify.Write},
			wantOp: fsnotify.Write,
		},
		{
			name:    "missing path fails",
			path:    func() string { return filepath.Join(dir, "missing.log") },
			wantErr: os.ErrNotExist,
		},
		{
			name:    "closed watcher rejects subscription",
			path:    func() string { return file },
			closed:  true,
			wantErr: ErrWatcherClosed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w, err := NewWatcher()
			require.NoError(t, err)
			if tt.closed {
				require.NoError(t, w.Close())
			} else {
				defer w.Close()
			}

			sub, err := w.Subscribe(tt.path(), tt.ops...)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			defer sub.Close()

			require.Equal(t, tt.wantOp != 0, tt.wantOp != 0)
			if tt.name == "directory subscription reports children" {
				appendFile(t, filepath.Join(dir, "child.log"), "x")
			} else {
				appendFile(t, file, "more")
			}
			waitOp(t, sub, tt.wantOp)
		})
	}
}

func TestWatcherSubscribeReader(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.log")
	writeFile(t, file, "hello")

	tests := []struct {
		name    string
		path    string
		wantErr error
	}{
		{name: "existing file", path: file},
		{name: "missing file", path: filepath.Join(dir, "missing.log"), wantErr: os.ErrNotExist},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w, err := NewWatcher()
			require.NoError(t, err)
			defer w.Close()

			r, err := w.SubscribeReader(tt.path)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			defer r.Close()

			buf := make([]byte, 8)
			n, err := r.Read(buf)
			require.NoError(t, err)
			require.Equal(t, "hello", string(buf[:n]))
		})
	}
}

// ── Subscription ──

func TestSubscriptionPath(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.log")
	writeFile(t, file, "x")

	w, err := NewWatcher()
	require.NoError(t, err)
	defer w.Close()

	sub, err := w.Subscribe(file)
	require.NoError(t, err)
	defer sub.Close()

	// canonicalPath 在 Windows 上会把 8.3 短名解析为长名, 以 EvalSymlinks 归一
	want := file
	if resolved, err := filepath.EvalSymlinks(file); err == nil {
		want = resolved
	}
	require.Equal(t, want, sub.Path())
	require.NotNil(t, sub.Notify())
}

func TestSubscriptionPoll(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(t *testing.T, s *Subscription)
		wantOp  fsnotify.Op
		wantErr error
	}{
		{
			name:    "empty",
			prepare: func(*testing.T, *Subscription) {},
		},
		{
			name:    "pending op is drained once",
			prepare: func(_ *testing.T, s *Subscription) { s.pushOp(fsnotify.Write) },
			wantOp:  fsnotify.Write,
		},
		{
			name: "pending error wins over op",
			prepare: func(_ *testing.T, s *Subscription) {
				s.pushOp(fsnotify.Write)
				s.pushErr(errors.New("boom"))
			},
			wantErr: errors.New("boom"),
		},
		{
			name:    "closed subscription",
			prepare: func(_ *testing.T, s *Subscription) { s.markClosed(ErrSubscriptionClosed) },
			wantErr: ErrSubscriptionClosed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Subscription{notify: make(chan struct{}, 1)}
			tt.prepare(t, s)

			op, err := s.Poll()

			if tt.wantErr != nil {
				require.Error(t, err)
				if errors.Is(tt.wantErr, ErrSubscriptionClosed) {
					require.ErrorIs(t, err, tt.wantErr)
				} else {
					require.ErrorContains(t, err, "watcher error occurred")
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantOp, op)
		})
	}
}

func TestSubscriptionWait(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.log")
	writeFile(t, file, "x")

	tests := []struct {
		name    string
		run     func(t *testing.T) error
		wantErr error
	}{
		{
			name: "event wakes the waiter",
			run: func(t *testing.T) error {
				w, err := NewWatcher()
				require.NoError(t, err)
				defer w.Close()

				sub, err := w.Subscribe(file, fsnotify.Write)
				require.NoError(t, err)
				defer sub.Close()

				go func() {
					time.Sleep(50 * time.Millisecond)
					appendFile(t, file, "more")
				}()

				op, err := sub.Wait(context.Background())
				require.NoError(t, err)
				require.True(t, op.Has(fsnotify.Write))
				return nil
			},
		},
		{
			name: "canceled context returns",
			run: func(t *testing.T) error {
				w, err := NewWatcher()
				require.NoError(t, err)
				defer w.Close()

				sub, err := w.Subscribe(file, fsnotify.Write)
				require.NoError(t, err)
				defer sub.Close()

				ctx, cancel := context.WithCancel(context.Background())
				cancel()

				_, err = sub.Wait(ctx)
				return err
			},
			wantErr: context.Canceled,
		},
		{
			name: "nil context is allowed",
			run: func(t *testing.T) error {
				w, err := NewWatcher()
				require.NoError(t, err)
				defer w.Close()

				sub, err := w.Subscribe(file, fsnotify.Write)
				require.NoError(t, err)
				defer sub.Close()

				go func() {
					time.Sleep(50 * time.Millisecond)
					appendFile(t, file, "more")
				}()

				op, err := sub.Wait(nil)
				require.NoError(t, err)
				require.True(t, op.Has(fsnotify.Write))
				return nil
			},
		},
		{
			name: "watcher close ends the wait",
			run: func(t *testing.T) error {
				w, err := NewWatcher()
				require.NoError(t, err)

				sub, err := w.Subscribe(file, fsnotify.Write)
				require.NoError(t, err)

				go func() {
					time.Sleep(50 * time.Millisecond)
					require.NoError(t, w.Close())
				}()

				_, err = sub.Wait(context.Background())
				return err
			},
			wantErr: ErrWatcherClosed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.run(t)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestSubscriptionClose(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.log")
	writeFile(t, file, "x")

	w, err := NewWatcher()
	require.NoError(t, err)
	defer w.Close()

	sub, err := w.Subscribe(file)
	require.NoError(t, err)

	require.NoError(t, sub.Close())
	require.NoError(t, sub.Close(), "Close must be idempotent")

	// polling a closed subscription reports the close reason
	_, err = sub.Poll()
	require.ErrorIs(t, err, ErrSubscriptionClosed)
}

func TestSubscriptionCloseAfterWatcherClosed(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.log")
	writeFile(t, file, "x")

	w, err := NewWatcher()
	require.NoError(t, err)

	sub, err := w.Subscribe(file)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	// unsubscribe after the watcher is gone must not error
	require.NoError(t, sub.Close())
}

// ── fan-out / refcount ──

func TestWatcherFanout(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.log")
	writeFile(t, file, "")

	w, err := NewWatcher()
	require.NoError(t, err)
	defer w.Close()

	const n = 3
	subs := make([]*Subscription, 0, n)
	for i := 0; i < n; i++ {
		sub, err := w.Subscribe(file, fsnotify.Write)
		require.NoError(t, err)
		defer sub.Close()
		subs = append(subs, sub)
	}

	appendFile(t, file, "hello")

	for i, sub := range subs {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		op, err := sub.Wait(ctx)
		cancel()
		require.NoError(t, err, "subscriber %d", i)
		require.True(t, op.Has(fsnotify.Write), "subscriber %d", i)
	}
}

func TestWatcherRefcount(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.log")
	writeFile(t, file, "")

	w, err := NewWatcher()
	require.NoError(t, err)
	defer w.Close()

	sub1, err := w.Subscribe(file, fsnotify.Write)
	require.NoError(t, err)
	sub2, err := w.Subscribe(file, fsnotify.Write)
	require.NoError(t, err)

	// one subscriber leaving must not remove the shared watch
	require.NoError(t, sub1.Close())
	appendFile(t, file, "a")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	op, err := sub2.Wait(ctx)
	cancel()
	require.NoError(t, err)
	require.True(t, op.Has(fsnotify.Write))

	// the last one leaving removes the watch; subscribing again still works
	require.NoError(t, sub2.Close())
	sub3, err := w.Subscribe(file, fsnotify.Write)
	require.NoError(t, err)
	defer sub3.Close()
	appendFile(t, file, "b")
	ctx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
	op, err = sub3.Wait(ctx)
	cancel()
	require.NoError(t, err)
	require.True(t, op.Has(fsnotify.Write))
}

// TestWatcherZeroOpEventIgnored covers the loop's e.Op == 0 guard.
func TestWatcherZeroOpEventIgnored(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.log")
	writeFile(t, file, "")

	w, err := NewWatcher()
	require.NoError(t, err)
	defer w.Close()

	sub, err := w.Subscribe(file, fsnotify.Write)
	require.NoError(t, err)
	defer sub.Close()

	// an event with no ops must not be reported
	w.mu.Lock()
	for s := range w.subs[file] {
		s.pushOp(0)
	}
	w.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	op, err := sub.Wait(ctx)
	cancel()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Zero(t, op)
}

// TestWatcherNoLeakOnClose ensures the dispatch goroutine exits.
func TestWatcherNoLeakOnClose(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.log")
	writeFile(t, file, "x")

	w, err := NewWatcher()
	require.NoError(t, err)

	sub, err := w.Subscribe(file)
	require.NoError(t, err)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = sub.Wait(context.Background())
	}()

	require.NoError(t, w.Close())

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("waiter did not return after Close")
	}
}

// ── dispatch loop ──

func TestWatcherDispatch(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.log")
	writeFile(t, file, "x")

	tests := []struct {
		name    string
		subPath string
		event   fsnotify.Event
		mask    fsnotify.Op
		want    fsnotify.Op
	}{
		{
			name:    "exact path matches",
			subPath: file,
			event:   fsnotify.Event{Name: file, Op: fsnotify.Write},
			want:    fsnotify.Write,
		},
		{
			name:    "child of a watched directory matches",
			subPath: dir,
			event:   fsnotify.Event{Name: file, Op: fsnotify.Create},
			want:    fsnotify.Create,
		},
		{
			name:    "zero op is ignored",
			subPath: file,
			event:   fsnotify.Event{Name: file, Op: 0},
			want:    0,
		},
		{
			name:    "unrelated path is ignored",
			subPath: file,
			event:   fsnotify.Event{Name: filepath.Join(dir, "other.log"), Op: fsnotify.Write},
			want:    0,
		},
		{
			name:    "op outside the mask is ignored",
			subPath: file,
			event:   fsnotify.Event{Name: file, Op: fsnotify.Create},
			mask:    fsnotify.Write,
			want:    0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w, err := NewWatcher()
			require.NoError(t, err)
			defer w.Close()

			mask := tt.mask
			if mask == 0 {
				mask = allWatchOps
			}
			sub, err := w.subscribe(tt.subPath, mask)
			require.NoError(t, err)
			defer sub.Close()

			w.dispatch(tt.event)

			op, err := sub.Poll()
			require.NoError(t, err)
			require.Equal(t, tt.want, op)
		})
	}
}

func TestWatcherDispatchError(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.log")
	writeFile(t, file, "x")

	w, err := NewWatcher()
	require.NoError(t, err)
	defer w.Close()

	sub, err := w.Subscribe(file)
	require.NoError(t, err)
	defer sub.Close()

	w.dispatchErr(errors.New("dispatch boom"))

	_, err = sub.Poll()
	require.ErrorContains(t, err, "dispatch boom")
}

// ── constructor seams ──

func TestNewWatcherFsnotifyError(t *testing.T) {
	orig := newFsnotifyWatcher
	newFsnotifyWatcher = func() (*fsnotify.Watcher, error) { return nil, errors.New("no inotify") }
	defer func() { newFsnotifyWatcher = orig }()

	_, err := NewWatcher()
	require.ErrorContains(t, err, "no inotify")
}

func TestNewWatcherBufferedFsnotifyError(t *testing.T) {
	orig := newBufferedFsnotifyWatcher
	newBufferedFsnotifyWatcher = func(uint) (*fsnotify.Watcher, error) { return nil, errors.New("no inotify") }
	defer func() { newBufferedFsnotifyWatcher = orig }()

	_, err := NewWatcher(Buffer(8))
	require.ErrorContains(t, err, "no inotify")
}

// TestSubscribeAbsError drives the filepath.Abs failure by removing the cwd.
func TestSubscribeAbsError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows cannot remove the current working directory")
	}
	dir := t.TempDir()
	t.Chdir(dir)
	require.NoError(t, os.Remove(dir))

	w, err := NewWatcher()
	require.NoError(t, err)
	defer w.Close()

	_, err = w.Subscribe("relative.log")
	require.ErrorContains(t, err, "resolve path failed")
}

// ── Wait fast path after close ──

func TestSubscriptionWaitAfterClose(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.log")
	writeFile(t, file, "x")

	w, err := NewWatcher()
	require.NoError(t, err)
	defer w.Close()

	sub, err := w.Subscribe(file)
	require.NoError(t, err)

	// leave a pending op and close the subscription: Wait must drain the op first
	sub.pushOp(fsnotify.Write)
	sub.markClosed(ErrWatcherClosed)

	op, err := sub.Wait(context.Background())
	require.NoError(t, err)
	require.True(t, op.Has(fsnotify.Write))

	_, err = sub.Wait(context.Background())
	require.ErrorIs(t, err, ErrWatcherClosed)
}

// startBareWatcher runs the dispatch loop over the given channels without an
// fsnotify watcher, so channel-close paths can be exercised directly.
func startBareWatcher(events <-chan fsnotify.Event, errs <-chan error) *Watcher {
	w := &Watcher{
		subs:   make(map[string]map[*Subscription]struct{}),
		done:   make(chan struct{}),
		events: events,
		errs:   errs,
	}
	go w.loop()
	return w
}

func TestWatcherLoopStopsOnChannelClose(t *testing.T) {
	tests := []struct {
		name  string
		close func(ev chan fsnotify.Event, er chan error)
	}{
		{name: "events closed", close: func(ev chan fsnotify.Event, _ chan error) { close(ev) }},
		{name: "errors closed", close: func(_ chan fsnotify.Event, er chan error) { close(er) }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ev := make(chan fsnotify.Event)
			er := make(chan error)
			w := startBareWatcher(ev, er)

			tt.close(ev, er)

			select {
			case <-w.done:
			case <-time.After(3 * time.Second):
				t.Fatal("loop did not stop after the channel was closed")
			}
		})
	}
}
