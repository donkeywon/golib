package workers

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/donkeywon/golib/util/cmds"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errBoom = errors.New("boom")

// captureCmd 捕获 Run 内部构造的 *exec.Cmd, 便于断言 WaitDelay/Cancel 等配置。
func captureCmd(store **exec.Cmd) cmds.Option {
	return func(cmd *exec.Cmd) { *store = cmd }
}

// logCtx 返回带缓冲 logger 的 ctx, 用于断言日志分支。
func logCtx(t *testing.T) (context.Context, *bytes.Buffer) {
	t.Helper()
	buf := &bytes.Buffer{}
	ctx := zerolog.New(buf).With().Logger().WithContext(context.Background())
	return ctx, buf
}

func TestCmdConfig(t *testing.T) {
	t.Run("NewCmd defaults", func(t *testing.T) {
		c := NewCmd("echo")
		assert.Equal(t, defaultStderrLimit, c.dumpStderrLimit)
		assert.Zero(t, c.AbortDelay())
		assert.True(t, c.SupportZeroCopy())
	})

	t.Run("WithOptions appends", func(t *testing.T) {
		c := NewCmd("echo").WithOptions(cmds.EnvKVs("A", "1"), cmds.EnvKVs("B", "2"))
		assert.Len(t, c.opts, 2)
	})

	t.Run("DumpStderrLimit", func(t *testing.T) {
		tests := []struct {
			name string
			n    int
			want int
		}{
			{"zero keeps default", 0, defaultStderrLimit},
			{"negative keeps default", -1, defaultStderrLimit},
			{"below floor clamps", 64, minStderrLimit},
			{"above floor wins", 4096, 4096},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				c := NewCmd("echo").DumpStderrLimit(tc.n)
				assert.Equal(t, tc.want, c.dumpStderrLimit)
			})
		}
	})

	t.Run("WithAbortDelay", func(t *testing.T) {
		tests := []struct {
			name string
			d    time.Duration
			set  bool
			want time.Duration
		}{
			{"positive", 2 * time.Second, true, 2 * time.Second},
			{"zero", 0, true, 0},
			{"negative ignored", -time.Second, false, 0},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				c := NewCmd("echo").WithAbortDelay(tc.d)
				assert.Equal(t, tc.set, c.hasAbortDelay)
				assert.Equal(t, tc.want, c.AbortDelay())
			})
		}
	})
}

func TestCmdRun(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		ctx, logs := logCtx(t)
		var captured *exec.Cmd
		err := NewCmd("sh", "-c", "echo hello").
			WithOptions(captureCmd(&captured)).
			Run(ctx, nil, io.Discard)
		require.NoError(t, err)
		require.NotNil(t, captured)
		assert.Zero(t, captured.WaitDelay, "默认不再设置 WaitDelay")
		assert.Contains(t, logs.String(), "cmd done")
	})

	t.Run("failure default case", func(t *testing.T) {
		ctx, logs := logCtx(t)
		err := NewCmd("sh", "-c", "exit 7").Run(ctx, nil, io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exec cmd failed")
		assert.Contains(t, logs.String(), "cmd failed")
	})

	t.Run("missing binary logs without exit code", func(t *testing.T) {
		ctx, logs := logCtx(t)
		err := NewCmd("definitely-not-exist-xyz-12345").Run(ctx, nil, io.Discard)
		require.Error(t, err)
		assert.Contains(t, logs.String(), "cmd failed")
		assert.NotContains(t, logs.String(), "exit_code", "ProcessState 为 nil 时不打 exit_code")
	})

	t.Run("canceled", func(t *testing.T) {
		ctx, logs := logCtx(t)
		ctx, cancel := context.WithCancel(ctx)

		done := make(chan error, 1)
		go func() {
			done <- NewCmd("sh", "-c", "exec sleep 30").WithAbortDelay(time.Second).Run(ctx, nil, io.Discard)
		}()
		time.Sleep(500 * time.Millisecond)
		cancel()

		select {
		case err := <-done:
			require.Error(t, err)
			assert.Contains(t, logs.String(), "cmd canceled")
		case <-time.After(15 * time.Second):
			t.Fatal("canceled cmd did not return")
		}
	})

	t.Run("deadline exceeded", func(t *testing.T) {
		ctx, logs := logCtx(t)
		ctx, cancel := context.WithDeadline(ctx, time.Now().Add(100*time.Millisecond))
		defer cancel()

		err := NewCmd("sh", "-c", "exec sleep 30").WithAbortDelay(time.Second).Run(ctx, nil, io.Discard)
		require.Error(t, err)
		assert.Contains(t, logs.String(), "cmd canceled")
	})

	t.Run("cancel flag set by custom cancel", func(t *testing.T) {
		ctx, logs := logCtx(t)
		ctx, cancel := context.WithCancel(ctx)

		c := NewCmd("sh", "-c", "exec sleep 30").WithAbortDelay(time.Second).WithOptions(func(cmd *exec.Cmd) {
			cmd.Cancel = func() error { return errBoom }
		})
		done := make(chan error, 1)
		go func() { done <- c.Run(ctx, nil, io.Discard) }()
		time.Sleep(500 * time.Millisecond)
		cancel()

		select {
		case err := <-done:
			require.Error(t, err)
			assert.Contains(t, logs.String(), "cmd canceled", "canceled 标记必须命中 canceled 日志分支")
		case <-time.After(15 * time.Second):
			t.Fatal("cmd did not return")
		}
	})

	t.Run("signaled via seam", func(t *testing.T) {
		old := isSignaled
		isSignaled = func(error) (bool, bool, syscall.Signal) { return true, false, syscall.SIGTERM }
		defer func() { isSignaled = old }()

		ctx, logs := logCtx(t)
		err := NewCmd("sh", "-c", "exit 9").Run(ctx, nil, io.Discard)
		require.Error(t, err)
		assert.Contains(t, logs.String(), "cmd signaled")
	})

	t.Run("stderr not truncated", func(t *testing.T) {
		ctx, _ := logCtx(t)
		err := NewCmd("sh", "-c", "echo boom-err 1>&2; exit 3").Run(ctx, nil, io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "stderr: boom-err")
	})

	t.Run("stderr truncated", func(t *testing.T) {
		ctx, _ := logCtx(t)
		c := NewCmd("sh", "-c", "printf 'y%.0s' $(seq 1 4000) 1>&2; exit 3").DumpStderrLimit(minStderrLimit)
		err := c.Run(ctx, nil, io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "stderr(truncated)")
	})
}

func TestCmdRunAbortDelayInterplay(t *testing.T) {
	tests := []struct {
		name          string
		configure     func(c *Cmd) *Cmd
		opts          []cmds.Option
		wantWaitDelay time.Duration
		wantAbort     time.Duration
	}{
		{
			name:          "default no wait delay",
			configure:     func(c *Cmd) *Cmd { return c },
			wantWaitDelay: 0,
			wantAbort:     0,
		},
		{
			name:          "abort delay sets both",
			configure:     func(c *Cmd) *Cmd { return c.WithAbortDelay(2 * time.Second) },
			wantWaitDelay: 2 * time.Second,
			wantAbort:     2 * time.Second,
		},
		{
			name: "abort delay keeps option wait delay",
			configure: func(c *Cmd) *Cmd {
				return c.WithAbortDelay(2 * time.Second).WithOptions(cmds.GracefulStop(3*time.Second, syscall.SIGTERM))
			},
			wantWaitDelay: 3 * time.Second,
			wantAbort:     2 * time.Second,
		},
		{
			name:          "explicit zero abort delay",
			configure:     func(c *Cmd) *Cmd { return c.WithAbortDelay(0) },
			wantWaitDelay: 0,
			wantAbort:     0,
		},
		{
			name: "graceful stop wait delay feeds abort delay",
			configure: func(c *Cmd) *Cmd {
				return c.WithOptions(cmds.GracefulStop(3*time.Second, syscall.SIGTERM))
			},
			wantWaitDelay: 3 * time.Second,
			wantAbort:     3 * time.Second,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _ := logCtx(t)
			var captured *exec.Cmd
			c := tc.configure(NewCmd("sh", "-c", "exit 1"))
			c.WithOptions(captureCmd(&captured))

			require.Error(t, c.Run(ctx, nil, io.Discard))
			require.NotNil(t, captured)
			assert.Equal(t, tc.wantWaitDelay, captured.WaitDelay)
			assert.Equal(t, tc.wantAbort, c.AbortDelay())
		})
	}
}

func TestCmdRunCancelAfterProcessExit(t *testing.T) {
	// 进程已退出、Cancel 返回 ErrProcessDone 时, 不得误标 canceled。
	ctx, logs := logCtx(t)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	blocker := &slowWriter{delay: time.Second}
	done := make(chan error, 1)
	go func() {
		done <- NewCmd("sh", "-c", "echo x; exit 3").Run(ctx, nil, blocker)
	}()
	time.Sleep(300 * time.Millisecond) // 进程已退出, copy goroutine 还卡在 blocker
	cancel()

	select {
	case err := <-done:
		require.Error(t, err)
		assert.Contains(t, logs.String(), "cmd failed", "ErrProcessDone 不得触发 canceled 标记")
	case <-time.After(15 * time.Second):
		t.Fatal("cmd did not return")
	}
}

func TestCmdRunNilCancel(t *testing.T) {
	// Option 把 Cancel 置 nil: 包装被跳过, 取消不杀进程, 进程自行退出。
	ctx, logs := logCtx(t)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	c := NewCmd("sh", "-c", "exit 1").WithOptions(func(cmd *exec.Cmd) { cmd.Cancel = nil })
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx, nil, io.Discard) }()
	time.Sleep(500 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		require.Error(t, err)
		assert.Contains(t, logs.String(), "cmd failed")
	case <-time.After(15 * time.Second):
		t.Fatal("cmd did not return")
	}
}

// slowWriter 每次写阻塞 delay, 拉大 exec copy goroutine 的窗口。
type slowWriter struct {
	delay time.Duration
}

func (w *slowWriter) Write(p []byte) (int, error) {
	time.Sleep(w.delay)
	return len(p), nil
}

var _ = os.Getpid // keep os import stable
