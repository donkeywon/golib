//go:build unix

package proc

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGroupExists(t *testing.T) {
	tests := []struct {
		name    string
		pgid    int
		wantErr bool
	}{
		{name: "zero pgid", pgid: 0, wantErr: true},
		{name: "pid 1 is rejected", pgid: 1, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ok, err := GroupExists(tt.pgid)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.True(t, ok)
		})
	}

	pgid, err := syscall.Getpgid(0)
	require.NoError(t, err)
	ok, err := GroupExists(pgid)
	require.NoError(t, err)
	require.True(t, ok, "自己的进程组一定存在")
}

func TestWaitGroupExit(t *testing.T) {
	// 非法 pgid: GroupExists 直接报错, 不会进入轮询
	err := WaitGroupExit(t.Context(), 1, time.Millisecond, 1)
	require.Error(t, err)
}

func TestKillAndKillGroupMissing(t *testing.T) {
	cmd := exec.Command("true")
	require.NoError(t, cmd.Run())
	pid := cmd.Process.Pid

	require.Error(t, Kill(pid, syscall.SIGTERM))
	require.Error(t, KillGroup(pid, syscall.SIGTERM))
}

func TestMustKillAlreadyGone(t *testing.T) {
	cmd := exec.Command("true")
	require.NoError(t, cmd.Run())

	require.NoError(t, MustKill(t.Context(), cmd.Process.Pid, time.Millisecond, 1, syscall.SIGTERM))
}

func TestMustKill(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	require.NoError(t, cmd.Start())
	// 子进程要有人回收, 否则一直是 zombie, kill(pid,0) 依然成功
	waited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(waited) }()

	require.NoError(t, MustKill(t.Context(), cmd.Process.Pid, 10*time.Millisecond, 500, syscall.SIGKILL))
	<-waited
}

func TestMustKillGroup(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, cmd.Start())
	waited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(waited) }()

	require.NoError(t, MustKillGroup(t.Context(), cmd.Process.Pid, 10*time.Millisecond, 500, syscall.SIGKILL))
	<-waited
}

func TestMustKillGroupInvalidPgid(t *testing.T) {
	err := MustKillGroup(t.Context(), 1, time.Millisecond, 1, syscall.SIGKILL)
	require.Error(t, err)
	require.False(t, os.IsNotExist(err))
}
