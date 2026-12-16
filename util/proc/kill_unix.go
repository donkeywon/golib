//go:build unix

package proc

import (
	"context"
	"errors"
	"syscall"
	"time"

	"github.com/donkeywon/golib/errs"
)

func Kill(pid int, sig syscall.Signal) error {
	return syscall.Kill(pid, sig)
}

func KillGroup(pid int, sig syscall.Signal) error {
	return syscall.Kill(-pid, sig)
}

func MustKill(ctx context.Context, pid int, interval time.Duration, count int, sig ...syscall.Signal) error {
	exists, err := Exists(pid)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	if len(sig) == 0 {
		return errs.Errorf("no signal provided")
	}

	for _, s := range sig {
		err := syscall.Kill(pid, s)
		if err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return nil
			}
			return err
		}

		err = WaitProcExit(ctx, pid, interval, count)
		if err == nil {
			return nil
		}
		if !errors.Is(err, ErrProcessNotExit) {
			return err
		}
	}

	return ErrProcessNotExit
}

func MustKillGroup(ctx context.Context, pgid int, interval time.Duration, count int, sig ...syscall.Signal) error {
	exists, err := GroupExists(pgid)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	if len(sig) == 0 {
		return errs.Errorf("no signal provided")
	}

	for _, s := range sig {
		err := syscall.Kill(-pgid, s)
		if err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return nil
			}
			return err
		}

		err = WaitGroupExit(ctx, pgid, interval, count)
		if !errors.Is(err, ErrProcessNotExit) {
			return err
		}
	}
	return ErrProcessNotExit
}

func GroupExists(pgid int) (bool, error) {
	if pgid <= 1 {
		return false, errs.Wrapf(syscall.EINVAL, "invalid pgid: %d", pgid)
	}

	err := syscall.Kill(-pgid, 0)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, syscall.ESRCH):
		return false, nil
	case errors.Is(err, syscall.EPERM):
		return true, nil
	default:
		return false, err
	}
}
