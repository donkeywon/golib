// Package workers provides the built-in pipeline workers: Cmd and Copy.
package workers

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync/atomic"
	"time"

	"github.com/donkeywon/golib/errs"
	"github.com/donkeywon/golib/pipeline"
	"github.com/donkeywon/golib/util/cmds"
	"github.com/donkeywon/golib/util/iou"
	"github.com/rs/zerolog"
)

const (
	defaultStderrLimit = 8 * 1024
	minStderrLimit     = 512
)

var (
	_ pipeline.Worker         = (*Cmd)(nil)
	_ pipeline.ZeroCopyWorker = (*Cmd)(nil)
	_ pipeline.AbortDelayer   = (*Cmd)(nil)
)

type Cmd struct {
	name string
	args []string

	opts            []cmds.Option
	dumpStderrLimit int

	abortDelay    time.Duration
	hasAbortDelay bool

	effectiveAbortDelay atomic.Int64
}

func NewCmd(name string, args ...string) *Cmd {
	return &Cmd{
		name:            name,
		args:            args,
		dumpStderrLimit: defaultStderrLimit,
	}
}

func (c *Cmd) WithOptions(opts ...cmds.Option) *Cmd {
	c.opts = append(c.opts, opts...)
	return c
}

func (c *Cmd) DumpStderrLimit(n int) *Cmd {
	if n > 0 {
		c.dumpStderrLimit = max(n, minStderrLimit)
	}
	return c
}

func (c *Cmd) WithAbortDelay(d time.Duration) *Cmd {
	if d >= 0 {
		c.abortDelay = d
		c.hasAbortDelay = true
		c.effectiveAbortDelay.Store(int64(d))
	}
	return c
}

func (c *Cmd) SupportZeroCopy() bool {
	return true
}

func (c *Cmd) AbortDelay() time.Duration {
	return time.Duration(c.effectiveAbortDelay.Load())
}

func (c *Cmd) Run(ctx context.Context, r io.Reader, w io.Writer) error {
	l := zerolog.Ctx(ctx).With().Str("cmd", c.name).Logger()

	cmd := exec.CommandContext(ctx, c.name, c.args...)
	cmd.Stdin = r
	cmd.Stdout = w
	cmds.WithOptions(cmd, c.opts...)
	stderrBuf := iou.NewKeepLastWriter(c.dumpStderrLimit)
	cmds.WithOptions(cmd, cmds.DumpStderr(stderrBuf))

	if c.hasAbortDelay {
		if c.abortDelay > 0 && cmd.WaitDelay == 0 {
			cmd.WaitDelay = c.abortDelay
		}
	} else {
		c.effectiveAbortDelay.Store(int64(max(cmd.WaitDelay, 0)))
	}

	var canceled atomic.Bool
	if origCancel := cmd.Cancel; origCancel != nil {
		cmd.Cancel = func() error {
			cancelErr := origCancel()
			if !errors.Is(cancelErr, os.ErrProcessDone) {
				canceled.Store(true)
			}
			return cancelErr
		}
	}

	err := cmd.Run()
	stderr := stderrBuf.Bytes()
	if err == nil {
		l.Info().Bytes("stderr", stderr).Msg("cmd done")
		return nil
	}

	isSignaled, isCoreDump, sig := cmds.IsSignaled(err)
	var (
		ev  *zerolog.Event
		msg string
	)
	switch {
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || canceled.Load():
		ev, msg = l.Info(), "cmd canceled"
	case isSignaled:
		ev, msg = l.Warn(), "cmd signaled"
	default:
		ev, msg = l.Error(), "cmd failed"
	}
	ev = ev.AnErr("err", err).Bytes("stderr", stderr)
	if cmd.ProcessState != nil {
		ev = ev.Int("exit_code", cmd.ProcessState.ExitCode()).
			Bool("is_signaled", isSignaled).
			Bool("is_coredump", isCoreDump).
			Str("signal", sig.String())
	}
	ev.Msg(msg)

	if len(stderr) > 0 {
		if stderrBuf.Truncated() {
			err = errs.Wrapf(err, "stderr(truncated): %s", stderr)
		} else {
			err = errs.Wrapf(err, "stderr: %s", stderr)
		}
	}

	return errs.Wrap(err, "exec cmd failed")
}
