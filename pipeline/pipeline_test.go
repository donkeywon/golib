package pipeline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// ── worker doubles ──

// fakeWorker is a plain Worker built on BaseWorker.
type fakeWorker struct{ BaseWorker }

func (w *fakeWorker) Run(context.Context) error { return nil }

// zeroCopyWorker advertises the zero-copy capability.
type zeroCopyWorker struct{ fakeWorker }

func (w *zeroCopyWorker) SupportZeroCopy() bool { return true }

// failInitWorker fails during Init.
type failInitWorker struct{ BaseWorker }

func (w *failInitWorker) Init(context.Context) error { return errors.New("init boom") }
func (w *failInitWorker) Run(context.Context) error  { return nil }

// errWorker fails during Run.
type errWorker struct{ fakeWorker }

func (w *errWorker) Run(context.Context) error { return errors.New("run boom") }

// panicWorker panics during Run.
type panicWorker struct{ fakeWorker }

func (w *panicWorker) Run(context.Context) error { panic("run panic") }

// blockOnWriteWorker blocks on its first write until the downstream end is
// closed. Used to prove the pipeline cascades a failure to its peers.
type blockOnWriteWorker struct{ BaseWorker }

func (w *blockOnWriteWorker) Run(context.Context) error {
	_, err := w.Writer().Write([]byte("x"))
	return err
}

// rawWorker implements Worker without BaseWorker, so it has no Close method.
type rawWorker struct {
	r io.Reader
	w io.Writer
}

func (w *rawWorker) Run(context.Context) error { return errors.New("raw boom") }

func (w *rawWorker) Writer() io.Writer                               { return w.w }
func (w *rawWorker) Reader() io.Reader                               { return w.r }
func (w *rawWorker) WriteToWriter(x io.Writer, _ ...WriterWrapFunc)  { w.w = x }
func (w *rawWorker) ReadFromReader(x io.Reader, _ ...ReaderWrapFunc) { w.r = x }
func (w *rawWorker) WithWriterWrappers(...WriterWrapFunc)            {}
func (w *rawWorker) WithReaderWrappers(...ReaderWrapFunc)            {}
func (w *rawWorker) WriterWrapped() bool                             { return false }
func (w *rawWorker) ReaderWrapped() bool                             { return false }
func (w *rawWorker) SupportZeroCopy() bool                           { return false }

// ── New / Add ──

func TestNewAndAdd(t *testing.T) {
	tests := []struct {
		name string
		add  int
		want int
	}{
		{name: "empty", add: 0, want: 0},
		{name: "two workers", add: 2, want: 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := New()
			for i := 0; i < tt.add; i++ {
				p.Add(&fakeWorker{})
			}
			require.Len(t, p.ws, tt.want)
		})
	}
}

// requirePanicsContains asserts fn panics with a message containing substr.
func requirePanicsContains(t *testing.T, substr string, fn func()) {
	t.Helper()
	defer func() {
		p := recover()
		require.NotNil(t, p, "expected a panic containing %q", substr)
		require.Contains(t, fmt.Sprint(p), substr)
	}()
	fn()
}

// ── Init ──

func TestPipelineInit(t *testing.T) {
	tests := []struct {
		name        string
		build       func() *Pipeline
		wantPanic   string
		wantOSPipes int
		wantIOPipe  bool
		check       func(t *testing.T, p *Pipeline)
	}{
		{
			name:      "no workers panics",
			build:     func() *Pipeline { return New() },
			wantPanic: "no workers",
		},
		{
			name:  "single worker needs no pipe",
			build: func() *Pipeline { return New().Add(&fakeWorker{}) },
		},
		{
			name:       "io pipe between workers",
			build:      func() *Pipeline { return New().Add(&fakeWorker{}, &fakeWorker{}) },
			wantIOPipe: true,
		},
		{
			name:        "zero copy workers get an os pipe",
			build:       func() *Pipeline { return New().Add(&zeroCopyWorker{}, &zeroCopyWorker{}) },
			wantOSPipes: 2,
		},
		{
			name: "writer wrapper disables zero copy",
			build: func() *Pipeline {
				w0, w1 := &zeroCopyWorker{}, &zeroCopyWorker{}
				w0.WithWriterWrappers(BufWrite(4))
				return New().Add(w0, w1)
			},
			wantIOPipe: true,
		},
		{
			name: "reader wrapper disables zero copy",
			build: func() *Pipeline {
				w0, w1 := &zeroCopyWorker{}, &zeroCopyWorker{}
				w1.WithReaderWrappers(BufRead(4))
				return New().Add(w0, w1)
			},
			wantIOPipe: true,
		},
		{
			name: "existing writer panics",
			build: func() *Pipeline {
				w0, w1 := &fakeWorker{}, &fakeWorker{}
				w0.WriteToWriter(&bytes.Buffer{})
				return New().Add(w0, w1)
			},
			wantPanic: "writer or reader already exists",
		},
		{
			name: "existing reader panics",
			build: func() *Pipeline {
				w0, w1 := &fakeWorker{}, &fakeWorker{}
				w1.ReadFromReader(&bytes.Buffer{})
				return New().Add(w0, w1)
			},
			wantPanic: "writer or reader already exists",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := tt.build()
			if tt.wantPanic != "" {
				requirePanicsContains(t, tt.wantPanic, func() { _ = p.Init(context.Background()) })
				return
			}

			require.NoError(t, p.Init(context.Background()))
			require.Len(t, p.osPipes, tt.wantOSPipes)
			if tt.wantIOPipe {
				require.Empty(t, p.osPipes)
				_, isPipe := p.ws[0].Writer().(*io.PipeWriter)
				require.True(t, isPipe, "expected an io.Pipe between workers")
			}
			if tt.wantOSPipes > 0 {
				require.IsType(t, &os.File{}, p.ws[0].Writer())
				require.IsType(t, &os.File{}, p.ws[1].Reader())
			}
		})
	}
}

func TestCloseOSPipes(t *testing.T) {
	tests := []struct {
		name      string
		build     func(t *testing.T) *Pipeline
		wantErr   bool
		wantAgain bool
	}{
		{
			name:  "no os pipes",
			build: func(*testing.T) *Pipeline { return New() },
		},
		{
			name: "os pipes are not idempotent",
			build: func(t *testing.T) *Pipeline {
				p := New().Add(&zeroCopyWorker{}, &zeroCopyWorker{})
				require.NoError(t, p.Init(context.Background()))
				return p
			},
			wantAgain: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := tt.build(t)

			err := p.closeOSPipes()
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			if tt.wantAgain {
				require.Error(t, p.closeOSPipes(), "second close reports already-closed files")
			}
		})
	}
}

// TestPipelineInitOSPipeError forces os.Pipe to fail by exhausting file descriptors.
func TestPipelineInitOSPipeError(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("rlimit semantics are only stable on linux")
	}

	var orig syscall.Rlimit
	require.NoError(t, syscall.Getrlimit(syscall.RLIMIT_NOFILE, &orig))
	low := orig
	low.Cur = 32
	defer func() { _ = syscall.Setrlimit(syscall.RLIMIT_NOFILE, &orig) }()
	require.NoError(t, syscall.Setrlimit(syscall.RLIMIT_NOFILE, &low))

	var held []*os.File
	defer func() {
		for _, f := range held {
			_ = f.Close()
		}
	}()
	for {
		f, err := os.Open("/dev/null")
		if err != nil {
			break
		}
		held = append(held, f)
	}

	p := New().Add(&zeroCopyWorker{}, &zeroCopyWorker{})
	err := p.Init(context.Background())

	require.ErrorContains(t, err, "create os pipe failed")
	require.Empty(t, p.osPipes)
}

// ── Run ──

func TestPipelineRun(t *testing.T) {
	tests := []struct {
		name    string
		build   func(t *testing.T) *Pipeline
		wantErr string
	}{
		{
			name: "worker error is reported",
			build: func(t *testing.T) *Pipeline {
				return New().Add(&errWorker{})
			},
			wantErr: "run boom",
		},
		{
			name: "worker panic is recovered",
			build: func(t *testing.T) *Pipeline {
				return New().Add(&panicWorker{})
			},
			wantErr: "panic on run worker",
		},
		{
			name: "worker init error",
			build: func(t *testing.T) *Pipeline {
				return New().Add(&failInitWorker{})
			},
			wantErr: "init boom",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := tt.build(t)

			err := p.Run(context.Background())

			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// TestPipelineRunCascadesCancel proves a failing worker unblocks its peers
// instead of hanging the whole pipeline.
func TestPipelineRunCascadesCancel(t *testing.T) {
	p := New().Add(&blockOnWriteWorker{}, &errWorker{})
	require.NoError(t, p.Init(context.Background()))

	done := make(chan error, 1)
	go func() { done <- p.Run(context.Background()) }()

	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("pipeline hung: a failed worker did not cancel its peers")
	}
}

// TestPipelineRunClosesPlainWorker covers the branch where the failed worker has
// no Close method: the pipeline closes its Reader/Writer directly.
func TestPipelineRunClosesPlainWorker(t *testing.T) {
	reader := &closerReader{}
	writer := &closerWriter{}
	w := &rawWorker{r: reader, w: writer}

	p := New().Add(w)
	require.NoError(t, p.Init(context.Background()))
	require.ErrorContains(t, p.Run(context.Background()), "raw boom")

	require.True(t, reader.closed, "pipeline must close the worker reader")
	require.True(t, writer.closed, "pipeline must close the worker writer")
}

// ── end to end with real workers ──

func TestPipelineEndToEnd(t *testing.T) {
	var out bytes.Buffer
	src := bytes.NewReader([]byte("hello pipeline"))

	p := New().Add(NewCopyWorker(4), NewCopyWorker(4))
	require.NoError(t, p.Init(context.Background()))

	// wire the source into the first worker and the sink from the last one
	p.ws[0].ReadFromReader(src)
	p.ws[1].WriteToWriter(&out)

	require.NoError(t, p.Run(context.Background()))
	require.Equal(t, "hello pipeline", out.String())
}
