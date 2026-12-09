package boot

import (
	"context"
	"os"
)

type DaemonType string

type Daemon interface {
	Run(context.Context) error
}

type initializer interface {
	Init(context.Context) error
}

type daemonInfo struct {
	d      Daemon
	ctx    context.Context
	cancel context.CancelCauseFunc
	done   chan struct{}
}

type signalError struct {
	signal os.Signal
}

type daemonFailedError struct {
	daemon DaemonType
}

func (e daemonFailedError) Error() string {
	return "daemon failed: " + string(e.daemon)
}

type daemonDoneError struct {
	daemon DaemonType
}

func (e daemonDoneError) Error() string {
	return "daemon done: " + string(e.daemon)
}

func (s signalError) Error() string {
	return s.signal.String()
}
