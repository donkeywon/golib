package proc

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestIsProcNotExist(t *testing.T) {
	require.True(t, isProcNotExist(os.ErrNotExist))
	require.False(t, isProcNotExist(nil))
}

func TestExists(t *testing.T) {
	ok, err := Exists(os.Getpid())
	require.NoError(t, err)
	require.True(t, ok)

	cmd := exec.Command("true")
	require.NoError(t, cmd.Run())
	ok, err = Exists(cmd.Process.Pid)
	require.NoError(t, err)
	require.False(t, ok, "已回收的 pid 不应再存在")
}

func TestWaitProcExit(t *testing.T) {
	t.Run("invalid interval", func(t *testing.T) {
		err := WaitProcExit(t.Context(), os.Getpid(), 0, 1)
		require.ErrorContains(t, err, "invalid wait interval")
	})

	t.Run("already gone", func(t *testing.T) {
		cmd := exec.Command("true")
		require.NoError(t, cmd.Run())

		require.NoError(t, WaitProcExit(t.Context(), cmd.Process.Pid, time.Millisecond, 1))
	})

	t.Run("still alive times out", func(t *testing.T) {
		err := WaitProcExit(t.Context(), os.Getpid(), time.Millisecond, 2)
		require.ErrorIs(t, err, ErrProcessNotExit)
	})

	t.Run("ctx canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		err := WaitProcExit(ctx, os.Getpid(), time.Millisecond, 0)
		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestCalcProcessesCPUPercentEmpty(t *testing.T) {
	cpu, err := CalcProcessesCPUPercent(t.Context(), time.Millisecond)
	require.NoError(t, err)
	require.Zero(t, cpu)
}

func TestCalcProcMemoryUsage(t *testing.T) {
	usage, err := CalcProcMemoryUsage(t.Context(), os.Getpid())
	require.NoError(t, err)
	require.Positive(t, usage)
}

func TestCalcProcTreeMemoryUsage(t *testing.T) {
	usage, err := CalcProcTreeMemoryUsage(t.Context(), os.Getpid())
	require.NoError(t, err)
	require.Positive(t, usage)
}

func TestFindAllChildrenPidSelf(t *testing.T) {
	_, err := FindAllChildrenPid(t.Context(), os.Getpid())
	require.NoError(t, err)
}
