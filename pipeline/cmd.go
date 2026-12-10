package pipeline

import (
	"context"
	"errors"
	"os/exec"

	"github.com/donkeywon/golib/errs"
	"github.com/donkeywon/golib/util/cmds"
	"github.com/donkeywon/golib/util/iou"
	"github.com/rs/zerolog"
)

const defaultStderrLimit = 8 * 1024

type cmdWorker struct {
	BaseWorker

	name string
	args []string

	opts            []cmds.Option
	dumpStderrLimit int
}

func NewCmdWorker(name string, args ...string) Worker {
	return &cmdWorker{
		name:            name,
		args:            args,
		dumpStderrLimit: defaultStderrLimit,
	}
}

func (c *cmdWorker) WithOptions(opts ...cmds.Option) {
	c.opts = append(c.opts, opts...)
}

func (c *cmdWorker) DumpStderrLimit(n int) {
	c.dumpStderrLimit = max(n, defaultStderrLimit)
}

func (c *cmdWorker) Run(ctx context.Context) (err error) {
	l := zerolog.Ctx(ctx).With().Str("cmd", c.name).Logger()

	ok := false
	defer func() {
		closeErr := c.Close(!ok)
		if closeErr != nil {
			err = errors.Join(err, errs.Wrap(closeErr, "close failed"))
		}
	}()

	cmd := exec.CommandContext(ctx, c.name, c.args...)
	if c.Reader() != nil {
		cmd.Stdin = c.Reader()
	}
	if c.Writer() != nil {
		cmd.Stdout = c.Writer()
	}
	cmds.WithOptions(cmd, c.opts...)
	stderrBuf := iou.NewKeepLastWriter(c.dumpStderrLimit)
	cmds.WithOptions(cmd, cmds.DumpStderr(stderrBuf))

	err = cmd.Run()
	stderr := stderrBuf.Bytes()
	if err == nil {
		ok = true
		l.Info().Bytes("stderr", stderr).Msg("cmd done")
		return nil
	}

	isSignaled, isCoreDump, sig := cmds.IsSignaled(err)
	exitCode := cmd.ProcessState.ExitCode()
	if errors.Is(err, context.Canceled) {
		l.Info().AnErr("err", err).Int("exit_code", exitCode).Bool("is_signaled", isSignaled).Bool("is_coredump", isCoreDump).Str("signal", sig.String()).Bytes("stderr", stderr).Msg("cmd canceled")
	} else if isSignaled {
		l.Warn().AnErr("err", err).Int("exit_code", exitCode).Bool("is_signaled", isSignaled).Bool("is_coredump", isCoreDump).Str("signal", sig.String()).Bytes("stderr", stderr).Msg("cmd signaled")
	} else {
		l.Error().AnErr("err", err).Int("exit_code", exitCode).Bool("is_signaled", isSignaled).Bool("is_coredump", isCoreDump).Str("signal", sig.String()).Bytes("stderr", stderr).Msg("cmd failed")
	}

	if len(stderr) > 0 {
		if stderrBuf.Truncated() {
			err = errs.Wrapf(err, "stderr(truncated): %s", stderr)
		} else {
			err = errs.Wrapf(err, "stderr: %s", stderr)
		}
	}

	return errs.Wrap(err, "exec cmd failed")
}

func (c *cmdWorker) SupportZeroCopy() bool {
	return true
}
