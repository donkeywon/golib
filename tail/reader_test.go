package tail

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/require"
)

// ── options ──

func TestOffsetOption(t *testing.T) {
	tests := []struct {
		name string
		in   int64
		want int64
	}{
		{name: "positive offset", in: 5, want: 5},
		{name: "zero offset", in: 0, want: 0},
		{name: "negative offset ignored", in: -1, want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &Reader{}
			Offset(tt.in)(r)
			require.Equal(t, tt.want, r.Offset())
		})
	}
}

func TestWithWatcherOption(t *testing.T) {
	tests := []struct {
		name string
		w    *Watcher
		want bool
	}{
		{name: "nil watcher ignored"},
		{name: "watcher stored", w: &Watcher{}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &Reader{}
			WithWatcher(tt.w)(r)
			require.Equal(t, tt.want, r.watcher != nil)
		})
	}
}

// ── NewReader ──

func TestNewReader(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.log")
	writeFile(t, file, "0123456789")

	tests := []struct {
		name    string
		path    func() string
		opts    func(t *testing.T) []Option
		wantErr error
		wantN   int64
	}{
		{
			name: "own watcher",
			path: func() string { return file },
		},
		{
			name:  "offset seeks into the file",
			path:  func() string { return file },
			opts:  func(*testing.T) []Option { return []Option{Offset(4)} },
			wantN: 4,
		},
		{
			name: "shared watcher",
			path: func() string { return file },
			opts: func(t *testing.T) []Option {
				w, err := NewWatcher()
				require.NoError(t, err)
				t.Cleanup(func() { _ = w.Close() })
				return []Option{WithWatcher(w)}
			},
		},
		{
			name:    "missing file",
			path:    func() string { return filepath.Join(dir, "missing.log") },
			wantErr: os.ErrNotExist,
		},
		{
			name:    "directory is rejected",
			path:    func() string { return dir },
			wantErr: ErrTailDir,
		},
		{
			name: "closed shared watcher is rejected",
			path: func() string { return file },
			opts: func(t *testing.T) []Option {
				w, err := NewWatcher()
				require.NoError(t, err)
				require.NoError(t, w.Close())
				return []Option{WithWatcher(w)}
			},
			wantErr: ErrWatcherClosed,
		},
		{
			name:    "symlink is followed",
			path:    func() string { return linkPath(file) },
			wantErr: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var opts []Option
			if tt.opts != nil {
				opts = tt.opts(t)
			}

			r, err := NewReader(tt.path(), opts...)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			defer r.Close()

			require.Equal(t, tt.wantN, r.Offset())
			require.NotNil(t, r.File())
		})
	}
}

func linkPath(target string) string {
	link := filepath.Join(filepath.Dir(target), "link-"+filepath.Base(target))
	if err := os.Symlink(target, link); err == nil {
		return link
	}
	return target
}

// ── Read ──

func TestReaderRead(t *testing.T) {
	tests := []struct {
		name        string
		setup       func(t *testing.T, r *Reader, path string)
		bufLen      int
		want        string
		wantErr     error
		eof         bool
		skipWindows bool
	}{
		{
			name:   "reads existing content",
			bufLen: 10,
			want:   "0123456789",
		},
		{
			name:   "zero length buffer returns immediately",
			bufLen: 0,
			want:   "",
		},
		{
			name: "closed reader reports EOF",
			setup: func(t *testing.T, r *Reader, _ string) {
				require.NoError(t, r.Close())
			},
			bufLen: 4,
			eof:    true,
		},
		{
			// os.Open 在 Windows 上不含 FILE_SHARE_DELETE, 打开中的文件无法被
			// 删除/改名, 该平台观测不到这两个事件 (生产限制)。
			name:        "removed file reports ErrFileRemoved",
			skipWindows: true,
			setup: func(t *testing.T, r *Reader, path string) {
				go func() {
					time.Sleep(50 * time.Millisecond)
					_ = os.Remove(path)
				}()
			},
			bufLen:  4,
			wantErr: ErrFileRemoved,
		},
		{
			name:        "renamed file reports ErrFileRenamed",
			skipWindows: true,
			setup: func(t *testing.T, r *Reader, path string) {
				go func() {
					time.Sleep(50 * time.Millisecond)
					_ = os.Rename(path, path+".1")
				}()
			},
			bufLen:  4,
			wantErr: ErrFileRenamed,
		},
		{
			name: "truncated file is re-read from the start",
			setup: func(t *testing.T, r *Reader, path string) {
				go func() {
					time.Sleep(50 * time.Millisecond)
					_ = os.Truncate(path, 0)
					time.Sleep(50 * time.Millisecond)
					appendFile(t, path, "new")
				}()
			},
			bufLen: 8,
			want:   "new",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.skipWindows && runtime.GOOS == "windows" {
				t.Skip("os.Open share mode prevents observing remove/rename on windows")
			}

			dir := t.TempDir()
			path := filepath.Join(dir, "a.log")
			writeFile(t, path, "0123456789")

			r, err := NewReader(path, Offset(10)) // start at EOF so Read has to wait
			require.NoError(t, err)

			if tt.name == "reads existing content" || tt.bufLen == 0 {
				// these cases read from the beginning
				require.NoError(t, r.Close())
				r, err = NewReader(path)
				require.NoError(t, err)
			}
			defer r.Close() // 重建后注册, 保证最终 reader 被关闭 (Windows 上句柄不释放会卡 TempDir 清理)

			if tt.setup != nil {
				tt.setup(t, r, path)
			}

			type result struct {
				s   string
				err error
			}
			done := make(chan result, 1)
			go func() {
				buf := make([]byte, tt.bufLen)
				n, err := r.Read(buf)
				done <- result{string(buf[:n]), err}
			}()

			select {
			case got := <-done:
				if tt.wantErr != nil {
					require.ErrorIs(t, got.err, tt.wantErr)
					return
				}
				if tt.eof {
					require.ErrorIs(t, got.err, io.EOF)
					return
				}
				require.NoError(t, got.err)
				require.Equal(t, tt.want, got.s)
			case <-time.After(3 * time.Second):
				t.Fatal("Read blocked")
			}
		})
	}
}

// TestReaderReadGenericError covers the non-EOF, non-closed read error branch by
// reading from a directory descriptor.
func TestReaderReadGenericError(t *testing.T) {
	dir := t.TempDir()

	f, err := os.Open(dir)
	require.NoError(t, err)

	r := &Reader{file: f, closed: make(chan struct{})}
	r.closeOnceFunc = func() error { return f.Close() }
	defer r.Close()

	_, err = r.Read(make([]byte, 8))
	require.Error(t, err)
}

// TestReaderCloseUnblocksRead ensures Close releases a blocked Read.
func TestReaderCloseUnblocksRead(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.log")
	writeFile(t, path, "")

	r, err := NewReader(path)
	require.NoError(t, err)

	errCh := make(chan error, 1)
	go func() {
		_, err := r.Read(make([]byte, 4))
		errCh <- err
	}()

	time.Sleep(50 * time.Millisecond)
	require.NoError(t, r.Close())

	select {
	case err := <-errCh:
		require.ErrorIs(t, err, io.EOF)
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not unblock Read")
	}
}

// ── internals ──

func TestResetOffsetIfTruncated(t *testing.T) {
	tests := []struct {
		name      string
		truncate  bool
		closeFile bool
		want      bool
		wantErr   error
	}{
		{name: "not truncated", want: false},
		{name: "truncated", truncate: true, want: true},
		{name: "closed file", closeFile: true, wantErr: io.EOF},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "a.log")
			writeFile(t, path, "0123456789")

			r, err := NewReader(path)
			require.NoError(t, err)

			r.offset.Store(10)
			if tt.truncate {
				require.NoError(t, os.Truncate(path, 0))
			}
			if tt.closeFile {
				require.NoError(t, r.file.Close())
			}
			t.Cleanup(func() { _ = r.Close() })

			got, err := r.resetOffsetIfTruncated()
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestReaderReadInternal(t *testing.T) {
	tests := []struct {
		name     string
		closeF   bool
		wantEOF  bool
		wantData bool
	}{
		{name: "reads data", wantData: true},
		{name: "closed file maps to io.EOF", closeF: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "a.log")
			writeFile(t, path, "abc")

			r, err := NewReader(path)
			require.NoError(t, err)
			defer r.Close()

			if tt.closeF {
				require.NoError(t, r.file.Close())
			}

			n, err := r.read(make([]byte, 4))
			if tt.closeF {
				require.ErrorIs(t, err, io.EOF)
				return
			}
			require.NoError(t, err)
			require.Equal(t, 3, n)
			require.EqualValues(t, 3, r.Offset())
		})
	}
}

func TestReaderCloseWithErr(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.log")
	writeFile(t, path, "x")

	r, err := NewReader(path)
	require.NoError(t, err)

	require.ErrorContains(t, r.closeWithErr(errors.New("boom")), "boom")
}

func TestReaderCloseIdempotent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.log")
	writeFile(t, path, "x")

	r, err := NewReader(path)
	require.NoError(t, err)

	require.NoError(t, r.Close())
	require.NoError(t, r.Close())
}

// TestReaderSharedWatcherFanout checks two Readers on one Watcher both wake up.
func TestReaderSharedWatcherFanout(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.log")
	writeFile(t, path, "")

	w, err := NewWatcher()
	require.NoError(t, err)
	defer w.Close()

	r1, err := w.SubscribeReader(path)
	require.NoError(t, err)
	defer r1.Close()
	r2, err := w.SubscribeReader(path)
	require.NoError(t, err)
	defer r2.Close()

	results := make(chan string, 2)
	for _, r := range []*Reader{r1, r2} {
		go func(r *Reader) {
			buf := make([]byte, 8)
			n, _ := r.Read(buf)
			results <- string(buf[:n])
		}(r)
	}

	time.Sleep(100 * time.Millisecond)
	appendFile(t, path, "hello")

	for i := 0; i < 2; i++ {
		select {
		case got := <-results:
			require.Equal(t, "hello", got)
		case <-time.After(3 * time.Second):
			t.Fatal("reader was not woken")
		}
	}
}

// silence unused import when the file is trimmed
var _ = context.Background
var _ = fsnotify.Write

// ── poll interval (fsnotify 兜底) ──

func TestPollIntervalOption(t *testing.T) {
	tests := []struct {
		name string
		in   time.Duration
		want time.Duration
	}{
		{name: "positive applied", in: time.Second, want: time.Second},
		{name: "zero ignored", in: 0, want: 0},
		{name: "negative ignored", in: -time.Second, want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &Reader{}
			PollInterval(tt.in)(r)
			require.Equal(t, tt.want, r.pollInterval)
		})
	}
}

// TestReaderPollFallback drives the timer branch of wait().
func TestReaderPollFallback(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.log")
	writeFile(t, path, "")

	r, err := NewReader(path, PollInterval(20*time.Millisecond))
	require.NoError(t, err)
	defer r.Close()

	type result struct {
		s   string
		err error
	}
	done := make(chan result, 1)
	go func() {
		buf := make([]byte, 8)
		n, err := r.Read(buf)
		done <- result{string(buf[:n]), err}
	}()

	time.Sleep(120 * time.Millisecond) // let the poll timer fire a few times
	appendFile(t, path, "polled")

	select {
	case got := <-done:
		require.NoError(t, got.err)
		require.Equal(t, "polled", got.s)
	case <-time.After(3 * time.Second):
		t.Fatal("poll fallback did not pick up the data")
	}
}

func TestReaderPollCloseUnblocks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.log")
	writeFile(t, path, "")

	r, err := NewReader(path, PollInterval(time.Hour))
	require.NoError(t, err)

	errCh := make(chan error, 1)
	go func() {
		_, err := r.Read(make([]byte, 4))
		errCh <- err
	}()
	time.Sleep(50 * time.Millisecond)

	require.NoError(t, r.Close())

	select {
	case err := <-errCh:
		require.ErrorIs(t, err, io.EOF)
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not unblock the polling Read")
	}
}

func TestReaderPollWatcherClosed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.log")
	writeFile(t, path, "")

	w, err := NewWatcher()
	require.NoError(t, err)

	r, err := w.SubscribeReader(path, PollInterval(time.Hour))
	require.NoError(t, err)
	defer r.Close()

	errCh := make(chan error, 1)
	go func() {
		_, err := r.Read(make([]byte, 4))
		errCh <- err
	}()
	time.Sleep(50 * time.Millisecond)

	require.NoError(t, w.Close())

	select {
	case err := <-errCh:
		require.ErrorIs(t, err, io.EOF)
	case <-time.After(3 * time.Second):
		t.Fatal("watcher close did not unblock the polling Read")
	}
}

// ── file lifecycle ──

func TestCheckFileLifecycle(t *testing.T) {
	tests := []struct {
		name        string
		action      func(t *testing.T, path string, r *Reader)
		wantErr     error
		wantPend    error
		skipWindows bool
	}{
		{name: "unchanged file"},
		{
			// os.Open 在 Windows 上不含 FILE_SHARE_DELETE, 打开中的文件无法被
			// 删除/改名, 该平台观测不到这两个事件 (生产限制)。
			name:        "removed file",
			action:      func(t *testing.T, path string, _ *Reader) { require.NoError(t, os.Remove(path)) },
			wantPend:    ErrFileRemoved,
			skipWindows: true,
		},
		{
			name:        "replaced file is a rename",
			skipWindows: true,
			action: func(t *testing.T, path string, _ *Reader) {
				require.NoError(t, os.Rename(path, path+".1"))
				writeFile(t, path, "new")
			},
			wantPend: ErrFileRenamed,
		},
		{
			name:    "closed descriptor",
			action:  func(t *testing.T, _ string, r *Reader) { require.NoError(t, r.file.Close()) },
			wantErr: io.EOF,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.skipWindows && runtime.GOOS == "windows" {
				t.Skip("os.Open share mode prevents observing remove/rename on windows")
			}

			dir := t.TempDir()
			path := filepath.Join(dir, "a.log")
			writeFile(t, path, "x")

			r, err := NewReader(path)
			require.NoError(t, err)
			defer r.Close()

			if tt.action != nil {
				tt.action(t, path, r)
			}

			err = r.checkFileLifecycle()
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.ErrorIs(t, r.pendingErr, tt.wantPend)
		})
	}
}

// ── event handling in Read ──

func TestReaderRemoveOp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.log")
	writeFile(t, path, "x")

	r, err := NewReader(path, Offset(1))
	require.NoError(t, err)
	defer r.Close()

	go func() {
		time.Sleep(50 * time.Millisecond)
		r.sub.pushOp(fsnotify.Remove)
	}()

	done := make(chan error, 1)
	go func() { _, err := r.Read(make([]byte, 4)); done <- err }()

	select {
	case err := <-done:
		require.ErrorIs(t, err, ErrFileRemoved)
	case <-time.After(3 * time.Second):
		t.Fatal("Read did not report the remove event")
	}
}

func TestReaderWaitError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.log")
	writeFile(t, path, "x")

	r, err := NewReader(path, Offset(1))
	require.NoError(t, err)
	defer r.Close()

	go func() {
		time.Sleep(50 * time.Millisecond)
		r.sub.pushErr(errors.New("sub boom"))
	}()

	done := make(chan error, 1)
	go func() { _, err := r.Read(make([]byte, 4)); done <- err }()

	select {
	case err := <-done:
		require.ErrorContains(t, err, "sub boom")
	case <-time.After(3 * time.Second):
		t.Fatal("Read did not surface the subscription error")
	}
}

// TestReaderOverflowIsNotFatal checks that an fsnotify overflow triggers a
// re-check instead of failing the reader.
func TestReaderOverflowIsNotFatal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.log")
	writeFile(t, path, "")

	r, err := NewReader(path)
	require.NoError(t, err)
	defer r.Close()

	go func() {
		time.Sleep(50 * time.Millisecond)
		r.sub.pushErr(fsnotify.ErrEventOverflow)
		time.Sleep(50 * time.Millisecond)
		appendFile(t, path, "after-overflow")
	}()

	done := make(chan string, 1)
	go func() {
		buf := make([]byte, 32)
		n, _ := r.Read(buf)
		done <- string(buf[:n])
	}()

	select {
	case got := <-done:
		require.Equal(t, "after-overflow", got)
	case <-time.After(3 * time.Second):
		t.Fatal("overflow should not stop the reader")
	}
}

// TestReaderClosedFile checks Read on an externally closed descriptor.
func TestReaderClosedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.log")
	writeFile(t, path, "abc")

	r, err := NewReader(path)
	require.NoError(t, err)
	defer r.Close()

	require.NoError(t, r.file.Close())

	_, err = r.Read(make([]byte, 4))
	require.ErrorIs(t, err, io.EOF)
}

func TestCloseWithErrJoined(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.log")
	writeFile(t, path, "x")

	r, err := NewReader(path)
	require.NoError(t, err)

	// closing the descriptor first makes Close() report an error, so closeWithErr
	// has to join both errors
	require.NoError(t, r.file.Close())

	err = r.closeWithErr(errors.New("boom"))
	require.ErrorContains(t, err, "boom")
}

// TestNewReaderOpenError covers the os.Open failure (stat succeeds, open does not).
func TestNewReaderOpenError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows chmod does not block same-user access")
	}
	if os.Geteuid() == 0 {
		t.Skip("running as root: permission checks do not apply")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "a.log")
	writeFile(t, path, "x")
	require.NoError(t, os.Chmod(path, 0o000))
	t.Cleanup(func() { _ = os.Chmod(path, 0o644) })

	_, err := NewReader(path)
	require.ErrorIs(t, err, os.ErrPermission)
}

func TestNewReaderWatcherError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.log")
	writeFile(t, path, "x")

	orig := newFsnotifyWatcher
	newFsnotifyWatcher = func() (*fsnotify.Watcher, error) { return nil, errors.New("no inotify") }
	defer func() { newFsnotifyWatcher = orig }()

	_, err := NewReader(path)
	require.ErrorContains(t, err, "create notify watcher failed")
}

// TestWatcherLoopErrorDispatch drives the loop's Errors branch.
func TestWatcherLoopErrorDispatch(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.log")
	writeFile(t, path, "x")

	w, err := NewWatcher()
	require.NoError(t, err)
	defer w.Close()

	sub, err := w.Subscribe(path)
	require.NoError(t, err)
	defer sub.Close()

	w.fw.Errors <- errors.New("loop boom")

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err = sub.Wait(ctx)
	require.ErrorContains(t, err, "loop boom")
}

// ── lifecycle checks driven from the event path ──

// lockDir removes all permissions from dir so that stat-ing paths inside it fails.
func lockDir(t *testing.T, dir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("windows chmod does not block directory access")
	}
	if os.Geteuid() == 0 {
		t.Skip("running as root: permission checks do not apply")
	}
	require.NoError(t, os.Chmod(dir, 0o000))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
}

func TestCheckFileLifecyclePathStatError(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	require.NoError(t, os.Mkdir(sub, 0o755))
	path := filepath.Join(sub, "a.log")
	writeFile(t, path, "x")

	r, err := NewReader(path)
	require.NoError(t, err)
	defer r.Close()

	lockDir(t, sub)

	require.ErrorIs(t, r.checkFileLifecycle(), os.ErrPermission)
}

// TestReaderOverflowLifecycleClosed covers the overflow branch when the file
// descriptor is already gone.
func TestReaderOverflowLifecycleClosed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.log")
	writeFile(t, path, "")

	r, err := NewReader(path)
	require.NoError(t, err)
	defer r.Close()

	done := make(chan error, 1)
	go func() { _, err := r.Read(make([]byte, 4)); done <- err }()
	time.Sleep(100 * time.Millisecond)

	require.NoError(t, r.file.Close())
	r.sub.pushErr(fsnotify.ErrEventOverflow)

	select {
	case err := <-done:
		require.ErrorIs(t, err, io.EOF)
	case <-time.After(3 * time.Second):
		t.Fatal("overflow lifecycle check did not unblock Read")
	}
}

// TestReaderOverflowLifecycleError covers the overflow branch when the lifecycle
// check itself fails.
func TestReaderOverflowLifecycleError(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	require.NoError(t, os.Mkdir(sub, 0o755))
	path := filepath.Join(sub, "a.log")
	writeFile(t, path, "")

	r, err := NewReader(path)
	require.NoError(t, err)
	defer r.Close()

	done := make(chan error, 1)
	go func() { _, err := r.Read(make([]byte, 4)); done <- err }()
	time.Sleep(100 * time.Millisecond)

	lockDir(t, sub)
	r.sub.pushErr(fsnotify.ErrEventOverflow)

	select {
	case err := <-done:
		require.ErrorIs(t, err, os.ErrPermission)
	case <-time.After(3 * time.Second):
		t.Fatal("overflow lifecycle error did not unblock Read")
	}
}

func TestReaderPollLifecycleClosed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.log")
	writeFile(t, path, "")

	r, err := NewReader(path, PollInterval(20*time.Millisecond))
	require.NoError(t, err)
	defer r.Close()

	done := make(chan error, 1)
	go func() { _, err := r.Read(make([]byte, 4)); done <- err }()
	time.Sleep(50 * time.Millisecond)

	require.NoError(t, r.file.Close())

	select {
	case err := <-done:
		require.ErrorIs(t, err, io.EOF)
	case <-time.After(3 * time.Second):
		t.Fatal("poll lifecycle check did not unblock Read")
	}
}

func TestReaderPollLifecycleError(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	require.NoError(t, os.Mkdir(sub, 0o755))
	path := filepath.Join(sub, "a.log")
	writeFile(t, path, "")

	r, err := NewReader(path, PollInterval(20*time.Millisecond))
	require.NoError(t, err)
	defer r.Close()

	done := make(chan error, 1)
	go func() { _, err := r.Read(make([]byte, 4)); done <- err }()
	time.Sleep(50 * time.Millisecond)

	lockDir(t, sub)

	select {
	case err := <-done:
		require.ErrorIs(t, err, os.ErrPermission)
	case <-time.After(3 * time.Second):
		t.Fatal("poll lifecycle error did not unblock Read")
	}
}
