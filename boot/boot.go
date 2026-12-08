package boot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/donkeywon/golib/buildinfo"
	"github.com/donkeywon/golib/errs"
	"github.com/donkeywon/golib/plugin"
	"github.com/donkeywon/golib/util/paths"
	"github.com/donkeywon/golib/util/reflects"
	"github.com/donkeywon/golib/util/v"
	"github.com/goccy/go-yaml"
	"github.com/goccy/go-yaml/ast"
	"github.com/goccy/go-yaml/parser"
	"github.com/jessevdk/go-flags"
	"github.com/rs/zerolog"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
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

type additionalCfg struct {
	ptr   any
	clone func() any
}

var (
	_daemonTypes []DaemonType // dependencies in order
	_daemonsMap  map[DaemonType]*daemonInfo

	_additionalCfgKeys []string
	_additionalCfgMap  = make(map[string]additionalCfg)

	_stopping atomic.Bool
)

// Reg register a Daemon creator and its config creator.
func Reg[C any](typ DaemonType, creator plugin.Creator[Daemon], cfgCreator plugin.CfgCreator[C]) {
	if _, exists := _additionalCfgMap[string(typ)]; exists {
		panic("daemon name conflict with additional cfg: " + string(typ))
	}
	if !slices.Contains(_daemonTypes, typ) {
		_daemonTypes = append(_daemonTypes, typ)
	}
	plugin.Reg(typ, creator, cfgCreator)
}

// RegCfg register additional config, cfg type must be pointer.
func RegCfg[C any](name string, cfg *C) {
	if slices.Contains(_daemonTypes, DaemonType(name)) {
		panic("cfg name conflict with daemon: " + name)
	}
	if cfg == nil {
		panic(fmt.Sprintf("nil cfg: %s/%T", name, cfg))
	}

	if _, exists := _additionalCfgMap[name]; !exists {
		_additionalCfgKeys = append(_additionalCfgKeys, name)
	}

	_additionalCfgMap[name] = additionalCfg{
		ptr: cfg,
		clone: func() any {
			clone := *cfg
			return &clone
		},
	}
}

func Get[D Daemon](typ DaemonType) D {
	d, exists := _daemonsMap[typ]
	if !exists {
		panic(fmt.Errorf("daemon %s not exists, register first or get after created", typ))
	}
	dd, ok := d.d.(D)
	if !ok {
		panic(fmt.Errorf("daemon %s is not type of %s", typ, reflect.TypeFor[D]()))
	}
	return dd
}

func Boot(opt ...Option) {
	opts, cfgMap := parseFlagsAndLoadCfg(opt...)
	l := buildLogger(&opts)
	l.Info().Str("version", buildinfo.Version).Str("build_time", buildinfo.BuildTime).Str("revision", buildinfo.Revision).Time("commit_time", buildinfo.CommitTime).Msg("init")

	ctx, cancel := context.WithCancelCause(context.Background())
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		s := <-sigCh
		cancel(signalError{s})
	}()

	var err error
	err = createDaemons(ctx, cfgMap, &opts, &l)
	if err != nil {
		if signaled, signal := isSignaled(ctx); signaled {
			l.Info().Str("signal", signal.String()).Err(err).Msg("signaled")
			os.Exit(0)
		}
		l.Error().Err(err).Msg("create daemons failed")
		os.Exit(1)
	}
	err = initDaemons(ctx, &l)
	if err != nil {
		if signaled, signal := isSignaled(ctx); signaled {
			l.Info().Str("signal", signal.String()).Err(err).Msg("signaled")
			os.Exit(0)
		}
		l.Error().Err(err).Msg("init daemons failed")
		os.Exit(1)
	}
	runDaemons(ctx, &opts, &l)
}

func isSignaled(ctx context.Context) (bool, os.Signal) {
	if serr, ok := errors.AsType[signalError](context.Cause(ctx)); ok {
		return true, serr.signal
	}
	return false, nil
}

func parseFlagsAndLoadCfg(opt ...Option) (options, map[string]any) {
	opts := createOptions(opt...)

	if opts.loggerCfgKey == "" {
		panic("empty logger cfg key")
	}
	if opts.loggerCreator == nil {
		panic("nil logger creator")
	}

	opts.CfgPath = preParseFlagsAndPrintHelpVersion(opts)
	cfgMap, cfgKeys := buildCfgMap(&opts, false)

	err := loadCfgFromFile(&opts, cfgMap)
	if err != nil {
		panic(errs.ErrToStackString(errs.Wrap(err, "load cfg from file failed")))
	}

	flagParser, err := buildFlagParser(&opts, cfgMap, cfgKeys)
	if err != nil {
		panic(errs.ErrToStackString(errs.Wrap(err, "build flag parser failed")))
	}

	err = loadCfgFromFlagsAndEnv(flagParser)
	if err != nil {
		panic(errs.ErrToStackString(errs.Wrap(err, "load cfg from flags and env failed")))
	}

	err = validateCfg(cfgMap)
	if err != nil {
		panic(errs.ErrToStackString(errs.Wrap(err, "validate cfg failed")))
	}

	return opts, cfgMap
}

func preParseFlagsAndPrintHelpVersion(opts options) string {
	dryRunOpts := opts
	dryRunCfgMap, dryRunCfgKeys := buildCfgMap(&dryRunOpts, true)
	dryRunParser, err := buildFlagParser(&dryRunOpts, dryRunCfgMap, dryRunCfgKeys)
	if err != nil {
		panic(errs.ErrToStackString(errs.Wrap(err, "build flag parser failed")))
	}

	_, err = dryRunParser.Parse()
	if err != nil {
		if e, ok := errors.AsType[*flags.Error](err); ok && e.Type == flags.ErrHelp {
			os.Exit(0)
		}

		// flag parser output content
		os.Exit(1)
	}

	if dryRunOpts.PrintVersion {
		fmt.Fprint(os.Stdout,
			"version:"+buildinfo.Version+"\n"+
				"build_time:"+buildinfo.BuildTime+"\n"+
				"commit_time:"+buildinfo.CommitTime.Local().Format(time.DateTime)+"\n"+
				"revision:"+buildinfo.Revision+"\n"+
				"go:"+runtime.Version()+"\n"+
				"arch:"+runtime.GOARCH+"\n")
		os.Exit(0)
	}
	return dryRunOpts.CfgPath
}

func buildLogger(options *options) zerolog.Logger {
	l, err := options.loggerCreator.Create()
	if err != nil {
		panic(errs.Wrap(err, "create logger failed"))
	}
	defaultContextLogger := l.With().Bool("logger_not_in_ctx", true).Logger()
	zerolog.DefaultContextLogger = &defaultContextLogger
	return l
}

func createDaemons(ctx context.Context, cfgMap map[string]any, options *options, l *zerolog.Logger) error {
	_daemonsMap = make(map[DaemonType]*daemonInfo, len(_daemonTypes))
	for _, daemonType := range _daemonTypes {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		var d Daemon
		cfg := cfgMap[string(daemonType)]
		if reflects.IsNil(cfg) {
			d = plugin.Create[Daemon](daemonType)
		} else {
			d = plugin.CreateWithCfg[Daemon](daemonType, reflect.ValueOf(cfg).Elem().Interface())
		}

		_daemonsMap[daemonType] = &daemonInfo{
			d:    d,
			done: make(chan struct{}),
		}

		dctx := l.With().Str("daemon", string(daemonType)).Logger().WithContext(ctx)
		onCreated := options.onCreated[daemonType]
		if onCreated != nil {
			onCreated(dctx, d)
		}
	}
	return nil
}

func initDaemons(ctx context.Context, l *zerolog.Logger) error {
	var err error
	for _, daemonType := range _daemonTypes {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		dctx := l.With().Str("daemon", string(daemonType)).Logger().WithContext(ctx)
		di := _daemonsMap[daemonType]
		if initer, ok := di.d.(initializer); ok {
			err = initer.Init(dctx)
			if err != nil {
				return errs.Wrapf(err, "init daemon failed: %s", daemonType)
			}
		}
	}
	return nil
}

func runDaemons(ctx context.Context, options *options, l *zerolog.Logger) {
	var hasErr atomic.Bool

	for _, daemonType := range _daemonTypes {
		di := _daemonsMap[daemonType]
		di.ctx, di.cancel = context.WithCancelCause(context.Background()) // no direct with ctx for stop in order
		di.ctx = l.With().Str("daemon", string(daemonType)).Logger().WithContext(di.ctx)
	}

	wg := &sync.WaitGroup{}
	for _, daemonType := range _daemonTypes {
		di := _daemonsMap[daemonType]
		if _stopping.Load() {
			l.Warn().Str("daemon", string(daemonType)).Msg("shutdown in progress, skip starting daemon")
			close(di.done)
			continue
		}
		wg.Go(func() {
			defer close(di.done)
			defer di.cancel(nil)

			e := di.d.Run(di.ctx)
			cause := context.Cause(di.ctx)
			dl := zerolog.Ctx(di.ctx)
			if se, ok := errors.AsType[signalError](cause); ok {
				dl.Info().Str("signal", se.signal.String()).AnErr("error", e).Msg("daemon signaled")
				return
			}
			if de, ok := errors.AsType[daemonDoneError](cause); ok {
				dl.Info().Str("done_daemon", string(de.daemon)).AnErr("error", e).Msg("daemon canceled caused by other daemon done")
				return
			}
			if de, ok := errors.AsType[daemonFailedError](cause); ok {
				dl.Info().Str("failed_daemon", string(de.daemon)).AnErr("error", e).Msg("daemon canceled caused by other daemon failed")
				return
			}

			hasErr.Store(true)
			if e == nil {
				dl.Error().Msg("daemon done, should not happen")
				go stopDaemons(daemonDoneError{daemonType}, options.daemonStopTimeout)
				return
			}
			if cause != nil {
				dl.Error().Err(cause).Msg("daemon failed")
			} else {
				dl.Error().Err(e).Msg("daemon failed")
			}
			go stopDaemons(daemonFailedError{daemonType}, options.daemonStopTimeout)
		})
	}

	go func() {
		<-ctx.Done()
		stopDaemons(context.Cause(ctx), options.daemonStopTimeout)
	}()

	wg.Wait()

	if hasErr.Load() {
		os.Exit(1)
	}
	os.Exit(0)
}

func stopDaemons(cause error, daemonStopTimeout time.Duration) {
	if !_stopping.CompareAndSwap(false, true) {
		return
	}
	for _, daemonType := range slices.Backward(_daemonTypes) {
		di := _daemonsMap[daemonType]
		di.cancel(cause)
		select {
		case <-di.done:
		case <-time.After(daemonStopTimeout):
		}
	}
}

func loadCfgFromFlagsAndEnv(flagParser *flags.Parser) error {
	_, err := flagParser.Parse()
	return err
}

func loadCfgFromFile(options *options, cfgMap map[string]any) error {
	cfgPath := options.CfgPath
	if cfgPath == "" {
		return nil
	}

	if !paths.FileExist(cfgPath) {
		return errs.Errorf("cfg file not exists: %s", cfgPath)
	}

	f, err := os.ReadFile(cfgPath)
	if err != nil {
		return errs.Wrap(err, "read cfg file failed")
	}

	af, err := parser.ParseBytes(f, 0)
	if err != nil {
		return errs.Wrap(err, "parse cfg file failed")
	}

	var (
		node ast.Node
		yp   *yaml.Path
	)
	for name, cfg := range cfgMap {
		yp, err = yaml.PathString("$." + name)
		if err != nil {
			return errs.Wrapf(err, "invalid cfg name: %s", name)
		}
		node, err = yp.FilterFile(af)
		if errors.Is(err, yaml.ErrNotFoundNode) {
			continue
		}
		if err != nil {
			return errs.Wrapf(err, "find cfg name in yaml failed: %s", name)
		}

		err = yaml.NodeToValue(node, cfg)
		if err != nil {
			return errs.Wrapf(err, "unmarshal cfg failed: %s", name)
		}
	}

	return nil
}

func validateCfg(cfgMap map[string]any) error {
	for name, cfg := range cfgMap {
		if !reflects.IsStructPointer(cfg) {
			continue
		}
		err := v.Struct(cfg)
		if err != nil {
			return errs.Wrapf(err, "invalid cfg: %s", name)
		}
	}
	return nil
}

func buildCfgMap(options *options, clone bool) (map[string]any, []string) {
	cfgMap := make(map[string]any, len(_daemonTypes)+len(_additionalCfgKeys)+1)
	cfgKeys := make([]string, 0, len(_daemonTypes)+len(_additionalCfgKeys)+1)

	cfgKeys = append(cfgKeys, options.loggerCfgKey)
	if clone {
		cfgMap[options.loggerCfgKey] = options.cloneLoggerCreator()
	} else {
		options.loggerCreator = reflects.ToPointerIfNot(options.loggerCreator).(LoggerCreator)
		cfgMap[options.loggerCfgKey] = options.loggerCreator
	}

	for _, daemonType := range _daemonTypes {
		cfg := plugin.CreateCfg[any](daemonType)
		if cfg == nil {
			continue
		}
		cfgMap[string(daemonType)] = reflects.ToPointerIfNot(cfg)
		cfgKeys = append(cfgKeys, string(daemonType))
	}
	for _, key := range _additionalCfgKeys {
		ac := _additionalCfgMap[key]
		if clone {
			cfgMap[key] = ac.clone()
		} else {
			cfgMap[key] = ac.ptr
		}
		cfgKeys = append(cfgKeys, key)
	}
	return cfgMap, cfgKeys
}

func buildFlagParser(options *options, cfgMap map[string]any, cfgKeys []string) (*flags.Parser, error) {
	var err error
	parser := flags.NewParser(nil, flags.Default)
	parser.NamespaceDelimiter = "-"
	parser.EnvNamespaceDelimiter = "_"

	var g *flags.Group
	g, err = parser.AddGroup("Application Options", "", options)
	if err != nil {
		return nil, errs.Wrapf(err, "add base flags failed")
	}
	g.EnvNamespace = strings.ToUpper(options.envPrefix)

	for _, name := range cfgKeys {
		if !reflects.IsStructPointer(cfgMap[name]) {
			continue
		}

		namespace := strings.ReplaceAll(name, ".", "_")
		g, err = parser.AddGroup(cases.Title(language.English).String(namespace)+" Options", "", cfgMap[name])
		if err != nil {
			return nil, errs.Wrapf(err, "add flags failed: %s", namespace)
		}
		g.Namespace = namespace
		if options.envPrefix != "" {
			g.EnvNamespace = strings.ToUpper(options.envPrefix + parser.EnvNamespaceDelimiter + namespace)
		} else {
			g.EnvNamespace = strings.ToUpper(namespace)
		}
	}

	return parser, nil
}
