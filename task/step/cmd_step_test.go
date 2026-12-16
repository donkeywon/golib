package step

import (
	"context"
	"runtime"
	"testing"

	"github.com/donkeywon/golib/consts"
	"github.com/stretchr/testify/require"
)

func newCmdStep(t *testing.T, cfg CmdStepCfg) *CmdStep {
	t.Helper()
	c := NewCmdStep()
	c.SetCfg(cfg)
	require.NoError(t, c.Init(t.Context()))
	return c
}

func TestCmdStepInitValidation(t *testing.T) {
	c := NewCmdStep()
	c.SetCfg(CmdStepCfg{})

	err := c.Init(t.Context())
	require.Error(t, err, "Name 是必填项")
}

func TestCmdStepRun(t *testing.T) {
	t.Run("success dumps stdout", func(t *testing.T) {
		c := newCmdStep(t, CmdStepCfg{Name: "echo", Args: []string{"hello"}, DumpStdout: true})

		require.NoError(t, c.Run(t.Context()))

		out, ok := c.Load(consts.FieldCmdStdout)
		require.True(t, ok)
		require.Equal(t, "hello\n", string(out.([]byte)))
	})

	t.Run("failure records exit code and stderr", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("depends on the unix `sh`")
		}

		c := newCmdStep(t, CmdStepCfg{
			Name:       "sh",
			Args:       []string{"-c", "echo oops >&2; exit 3"},
			DumpStderr: true,
		})

		err := c.Run(t.Context())
		require.Error(t, err)

		code, ok := c.Load(consts.FieldCmdExitCode)
		require.True(t, ok)
		require.Equal(t, 3, code)

		stderr, ok := c.Load(consts.FieldCmdStderr)
		require.True(t, ok)
		require.Equal(t, "oops\n", string(stderr.([]byte)))
	})

	t.Run("missing binary", func(t *testing.T) {
		c := newCmdStep(t, CmdStepCfg{Name: "definitely-no-such-binary-xyz"})

		err := c.Run(t.Context())
		require.Error(t, err)

		// 进程没起来: ProcessState 为 nil, ExitCode() 返回 -1
		code, ok := c.Load(consts.FieldCmdExitCode)
		require.True(t, ok)
		require.Equal(t, -1, code)
	})

	t.Run("canceled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		c := newCmdStep(t, CmdStepCfg{Name: "sleep", Args: []string{"30"}})
		require.Error(t, c.Run(ctx))
	})

	t.Run("respects working dir", func(t *testing.T) {
		dir := t.TempDir()
		c := newCmdStep(t, CmdStepCfg{Name: "pwd", WorkingDir: dir, DumpStdout: true})

		require.NoError(t, c.Run(t.Context()))

		out, ok := c.Load(consts.FieldCmdStdout)
		require.True(t, ok)
		require.Contains(t, string(out.([]byte)), dir[len(dir)-6:])
	})
}

func TestCmdStepOptions(t *testing.T) {
	c := newCmdStep(t, CmdStepCfg{Name: "echo", Args: []string{"x"}, DumpStdout: true})
	c.CmdOptions()

	require.NoError(t, c.Run(t.Context()))
}
