package boot

import (
	"context"
	"fmt"
	"reflect"
	"time"

	"github.com/donkeywon/golib/logs"
	"github.com/donkeywon/golib/util/reflects"
	"github.com/rs/zerolog"
)

type OnCreatedFunc func(context.Context, Daemon)

type Option func(*booterOption)

type LoggerCreator interface {
	Create() (zerolog.Logger, error)
}

type booterOption struct {
	CfgPath      string `env:"CFG_PATH" description:"config file path"   long:"config"  short:"c"`
	PrintVersion bool   `               description:"print version info" long:"version" short:"v"`

	loggerCfgKey      string
	loggerCreator     LoggerCreator
	envPrefix         string
	onCreated         map[DaemonType]OnCreatedFunc
	daemonStopTimeout time.Duration
}

func (o *booterOption) cloneLoggerCreator() any {
	rv := reflect.ValueOf(o.loggerCreator)
	if !rv.IsValid() {
		return nil
	}
	if rv.Kind() == reflect.Pointer {
		if rv.IsNil() || rv.Elem().Kind() != reflect.Struct {
			return o.loggerCreator
		}
		cp := reflect.New(rv.Type().Elem())
		cp.Elem().Set(rv.Elem())
		return cp.Interface()
	}
	return reflects.ToPointerIfNot(o.loggerCreator)
}

func createOptions(opt ...Option) booterOption {
	options := booterOption{
		onCreated:         make(map[DaemonType]OnCreatedFunc),
		loggerCfgKey:      "log",
		loggerCreator:     logs.NewRotateLoggerCreator(),
		daemonStopTimeout: time.Second * 10,
	}

	for _, o := range opt {
		o(&options)
	}

	return options
}

func CfgPath(cfgPath string) Option {
	return func(o *booterOption) {
		o.CfgPath = cfgPath
	}
}

func EnvPrefix(envPrefix string) Option {
	return func(o *booterOption) {
		o.envPrefix = envPrefix
	}
}

func WithLoggerCreator(cfgKey string, c LoggerCreator) Option {
	if cfgKey == "" {
		panic("empty logger cfg key")
	}
	if c == nil || reflects.IsNil(c) {
		panic("nil logger creator")
	}
	return func(o *booterOption) {
		o.loggerCfgKey = cfgKey
		o.loggerCreator = c
	}
}

func OnCreated[D Daemon](t DaemonType, f func(context.Context, D)) Option {
	return func(o *booterOption) {
		o.onCreated[t] = func(ctx context.Context, d Daemon) {
			dd, ok := d.(D)
			if !ok {
				panic(fmt.Errorf("on created hook of %s: daemon is %T, want %s", t, d, reflect.TypeFor[D]()))
			}
			f(ctx, dd)
		}
	}
}

func DaemonStopTimeout(t time.Duration) Option {
	return func(o *booterOption) {
		if t > 0 {
			o.daemonStopTimeout = t
		}
	}
}
