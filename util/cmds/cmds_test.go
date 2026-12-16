package cmds

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWithOptionsSkipsNil(t *testing.T) {
	cmd := exec.Command("true")
	WithOptions(cmd, nil, WorkingDir("."), nil)

	require.Equal(t, ".", cmd.Dir)
}

func TestWorkingDir(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("true")
	WorkingDir(dir)(cmd)

	require.Equal(t, dir, cmd.Dir)
}

func TestEnvMap(t *testing.T) {
	t.Run("empty map is a no-op", func(t *testing.T) {
		cmd := exec.Command("true")
		EnvMap(nil)(cmd)
		require.Nil(t, cmd.Env)
	})

	t.Run("appends to os.Environ", func(t *testing.T) {
		cmd := exec.Command("true")
		EnvMap(map[string]string{"A": "1", "B": "2"})(cmd)

		require.Len(t, cmd.Env, len(os.Environ())+2)
		require.Contains(t, cmd.Env, "A=1")
		require.Contains(t, cmd.Env, "B=2")
	})

	t.Run("keeps existing env", func(t *testing.T) {
		cmd := exec.Command("true")
		cmd.Env = []string{"X=0"}
		EnvMap(map[string]string{"A": "1"})(cmd)

		require.Equal(t, []string{"X=0", "A=1"}, cmd.Env)
	})
}

func TestEnvKVs(t *testing.T) {
	t.Run("pairs", func(t *testing.T) {
		cmd := exec.Command("true")
		cmd.Env = []string{}
		EnvKVs("A", "1", "B", "2")(cmd)

		require.Equal(t, []string{"A=1", "B=2"}, cmd.Env)
	})

	t.Run("empty is a no-op", func(t *testing.T) {
		cmd := exec.Command("true")
		EnvKVs()(cmd)
		require.Nil(t, cmd.Env)
	})

	t.Run("odd count panics", func(t *testing.T) {
		cmd := exec.Command("true")
		require.PanicsWithValue(t, "odd env kv count", func() { EnvKVs("A", "1", "B")(cmd) })
	})
}

func TestWaitDelay(t *testing.T) {
	cmd := exec.Command("true")
	WaitDelay(2 * time.Second)(cmd)

	require.Equal(t, 2*time.Second, cmd.WaitDelay)
}

func TestDumpStdout(t *testing.T) {
	t.Run("sets stdout when empty", func(t *testing.T) {
		cmd := exec.Command("true")
		var buf bytes.Buffer
		DumpStdout(&buf)(cmd)

		require.Same(t, &buf, cmd.Stdout)
	})

	t.Run("wraps existing stdout with MultiWriter", func(t *testing.T) {
		cmd := exec.Command("true")
		cmd.Stdout = io.Discard
		var buf bytes.Buffer
		DumpStdout(&buf)(cmd)

		_, _ = cmd.Stdout.Write([]byte("hi"))
		require.Equal(t, "hi", buf.String(), "existing stdout must be preserved via io.MultiWriter")
	})
}

func TestDumpStderr(t *testing.T) {
	t.Run("sets stderr when empty", func(t *testing.T) {
		cmd := exec.Command("true")
		var buf bytes.Buffer
		DumpStderr(&buf)(cmd)

		require.Same(t, &buf, cmd.Stderr)
	})

	t.Run("wraps existing stderr", func(t *testing.T) {
		cmd := exec.Command("true")
		cmd.Stderr = io.Discard
		var buf bytes.Buffer
		DumpStderr(&buf)(cmd)

		_, _ = cmd.Stderr.Write([]byte("hi"))
		require.Equal(t, "hi", buf.String())
	})
}

func TestGracefulStop(t *testing.T) {
	t.Run("negative wait delay panics", func(t *testing.T) {
		require.PanicsWithValue(t, "invalid cmd GracefulStop waitDelay: -1s", func() {
			GracefulStop(-time.Second, os.Interrupt)
		})
	})

	t.Run("keeps existing WaitDelay", func(t *testing.T) {
		cmd := exec.Command("true")
		cmd.WaitDelay = time.Minute
		GracefulStop(time.Second, os.Interrupt)(cmd)

		require.Equal(t, time.Minute, cmd.WaitDelay)
		require.NotNil(t, cmd.Cancel)
	})

	t.Run("cancel signals the process", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("windows has no signaled process states")
		}

		ctx, cancel := context.WithCancel(t.Context())
		cmd := exec.CommandContext(ctx, "sleep", "30")
		GracefulStop(time.Second, os.Interrupt)(cmd)

		require.NoError(t, cmd.Start())
		cancel()

		err := cmd.Wait()
		require.Error(t, err)
		isSignaled, _, _ := IsSignaled(err)
		require.True(t, isSignaled)
	})
}

func TestIsSignaled(t *testing.T) {
	t.Run("nil error", func(t *testing.T) {
		isSignaled, isCoreDump, sig := IsSignaled(nil)
		require.False(t, isSignaled)
		require.False(t, isCoreDump)
		require.Equal(t, -1, int(sig))
	})

	t.Run("non exit error", func(t *testing.T) {
		isSignaled, _, sig := IsSignaled(errors.New("not an exit error"))
		require.False(t, isSignaled)
		require.Equal(t, -1, int(sig))
	})

	t.Run("exit error", func(t *testing.T) {
		err := exec.Command("true").Run()
		require.NoError(t, err)

		cmd := exec.Command("false")
		err = cmd.Run()
		require.Error(t, err)

		isSignaled, isCoreDump, sig := IsSignaled(err)
		require.False(t, isSignaled)
		require.False(t, isCoreDump)
		require.Equal(t, -1, int(sig))
	})

	t.Run("signaled process", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("windows has no signaled process states")
		}

		cmd := exec.Command("sleep", "30")
		require.NoError(t, cmd.Start())
		require.NoError(t, cmd.Process.Signal(os.Interrupt))

		err := cmd.Wait()
		require.Error(t, err)

		isSignaled, isCoreDump, sig := IsSignaled(err)
		require.True(t, isSignaled)
		require.False(t, isCoreDump)
		require.NotEqual(t, -1, int(sig))
	})
}

// 编译期保证 Option 类型符合预期, 防止签名漂移
var _ Option = WorkingDir("")
var _ = strings.TrimSpace
