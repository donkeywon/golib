package boot

import (
	"context"
	"fmt"
	"os"
)

// DaemonType names a daemon in configuration and in the registry.
type DaemonType string

// Daemon is a supervised component. Run blocks until ctx is canceled or the daemon
// fails; an optional Init(ctx) error runs once, before any daemon starts.
type Daemon interface {
	Run(context.Context) error
}

type initializer interface {
	Init(context.Context) error
}

// AdditionalCfg is a config block registered under its own name (for example a
// service's config).
type AdditionalCfg struct {
	name  string
	ptr   any
	clone func() any
}

func NewAdditionalCfg[C any](name string, cfg *C) AdditionalCfg {
	if name == "" {
		panic("empty cfg name")
	}
	if cfg == nil {
		panic(fmt.Sprintf("nil cfg: %s/%T", name, cfg))
	}
	return AdditionalCfg{
		name: name,
		ptr:  cfg,
		clone: func() any {
			clone := *cfg
			return &clone
		},
	}
}

type AdditionalCfgProvider interface {
	AdditionalCfgs() []AdditionalCfg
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
