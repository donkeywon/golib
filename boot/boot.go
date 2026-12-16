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

var defaultBooter = New()

type ctxKeyBooter struct{}

// Booter registers daemon types, loads config and supervises the daemons:
// create -> Init (registration order) -> Run concurrently -> stop in reverse order.
type Booter struct {
	pluginRegistry *plugin.Registry

	daemonTypes []DaemonType // dependencies in order
	daemonsMap  map[DaemonType]*daemonInfo

	additionalCfgKeys []string
	additionalCfgMap  map[string]AdditionalCfg

	stopping atomic.Bool
}

// FromCtx returns the Booter that Boot stored in ctx; it panics when absent.
func FromCtx(ctx context.Context) *Booter {
	b := ctx.Value(ctxKeyBooter{})
	if b == nil {
		panic("no booter found")
	}
	return b.(*Booter)
}

// WithCtx returns a context carrying Booter.
func WithCtx(ctx context.Context, b *Booter) context.Context {
	return context.WithValue(ctx, ctxKeyBooter{}, b)
}

// New creates an empty Booter.
func New() *Booter {
	return &Booter{
		pluginRegistry:   plugin.NewRegistry(),
		additionalCfgMap: make(map[string]AdditionalCfg),
	}
}

// Reg registers a daemon type together with its config creator.
func (b *Booter) Reg[C any](typ DaemonType, creator plugin.Creator[Daemon], cfgCreator plugin.CfgCreator[C]) *Booter {
	if typ == "" {
		panic("empty daemon type")
	}
	if _, exists := b.additionalCfgMap[string(typ)]; exists {
		panic("daemon name conflict with additional cfg: " + string(typ))
	}
	if !slices.Contains(b.daemonTypes, typ) {
		b.daemonTypes = append(b.daemonTypes, typ)
	}
	b.pluginRegistry.Reg(typ, creator, cfgCreator)
	return b
}

// RegCfg registers a standalone config block, parsed like a daemon config.
func (b *Booter) RegCfg[C any](name string, cfg *C) *Booter {
	if slices.Contains(b.daemonTypes, DaemonType(name)) {
		panic("cfg name conflict with daemon: " + name)
	}
	ac := NewAdditionalCfg(name, cfg)

	if _, exists := b.additionalCfgMap[name]; !exists {
		b.additionalCfgKeys = append(b.additionalCfgKeys, name)
	}
	b.additionalCfgMap[name] = ac
	return b
}

// Get returns the daemon of type D created by Boot; it panics when missing.
func (b *Booter) Get[D Daemon](typ DaemonType) D {
	d, exists := b.daemonsMap[typ]
	if !exists {
		panic(fmt.Errorf("daemon %s not exists, register first or get after created", typ))
	}
	dd, ok := d.d.(D)
	if !ok {
		panic(fmt.Errorf("daemon %s is not type of %s", typ, reflect.TypeFor[D]()))
	}
	return dd
}

// Boot loads config, creates daemons, calls Init in registration order, runs them
// and stops them in reverse order on a signal or when any daemon exits.
func (b *Booter) Boot(ctx context.Context, opt ...Option) error {
	if err := b.createDaemons(); err != nil {
		return errs.Wrapf(err, "create daemons failed")
	}

	opts, cfgMap := b.parseFlagsAndLoadCfg(opt...)
	l := buildLogger(&opts)
	l.Info().Str("version", buildinfo.Version).Str("build_time", buildinfo.BuildTime).Str("revision", buildinfo.Revision).Time("commit_time", buildinfo.CommitTime).Msg("init")

	var cancel context.CancelCauseFunc
	ctx, cancel = context.WithCancelCause(WithCtx(ctx, b))
	defer cancel(nil)
	stopSignals := watchSignals(ctx, cancel)
	defer stopSignals()

	if err := b.configureDaemons(ctx, cfgMap, &opts, &l); err != nil {
		if signaled, signal := isSignaled(ctx); signaled {
			l.Info().Str("signal", signal.String()).Err(err).Msg("signaled")
			return nil
		}
		l.Error().Err(err).Msg("configure daemons failed")
		return errs.Wrapf(err, "configure daemons failed")
	}
	if err := b.initDaemons(ctx, &l); err != nil {
		if signaled, signal := isSignaled(ctx); signaled {
			l.Info().Str("signal", signal.String()).Err(err).Msg("signaled")
			return nil
		}
		l.Error().Err(err).Msg("init daemons failed")
		return errs.Wrapf(err, "init daemons failed")
	}

	if signaled, sig := isSignaled(ctx); signaled {
		l.Info().Str("signal", sig.String()).Msg("signaled")
		return nil
	}
	return b.runDaemons(ctx, &opts, &l)
}

func isSignaled(ctx context.Context) (bool, os.Signal) {
	if serr, ok := errors.AsType[signalError](context.Cause(ctx)); ok {
		return true, serr.signal
	}
	return false, nil
}

var newSignalChan = func() chan os.Signal {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT)
	return ch
}

var watchSignals = func(ctx context.Context, cancel context.CancelCauseFunc) func() {
	sigCh := newSignalChan()
	go func() {
		select {
		case s := <-sigCh:
			cancel(signalError{s})
		case <-ctx.Done():
		}
	}()
	return func() { signal.Stop(sigCh) }
}

func (b *Booter) parseFlagsAndLoadCfg(opt ...Option) (booterOption, map[string]any) {
	opts := createOptions(opt...)

	additionalCfgs := b.collectAdditionalCfgs()
	opts.CfgPath = b.preParseFlagsAndPrintHelpVersion(opts, additionalCfgs)
	cfgMap, cfgKeys := b.buildCfgMap(&opts, additionalCfgs, false)

	err := loadCfgFromFile(&opts, cfgMap, cfgKeys)
	if err != nil {
		panic(errs.ErrToStackString(errs.Wrap(err, "load cfg from file failed")))
	}

	flagParser := mustBuildFlagParser(&opts, cfgMap, cfgKeys)
	loadCfgFromFlagsAndEnv(flagParser)

	err = validateCfg(cfgMap, cfgKeys)
	if err != nil {
		panic(errs.ErrToStackString(errs.Wrap(err, "validate cfg failed")))
	}

	return opts, cfgMap
}

func (b *Booter) preParseFlagsAndPrintHelpVersion(opts booterOption, additionalCfgs []AdditionalCfg) string {
	dryRunOpts := opts
	dryRunCfgMap, dryRunCfgKeys := b.buildCfgMap(&dryRunOpts, additionalCfgs, true)
	dryRunParser := mustBuildFlagParser(&dryRunOpts, dryRunCfgMap, dryRunCfgKeys)

	_, err := dryRunParser.Parse()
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

func buildLogger(options *booterOption) zerolog.Logger {
	l, err := options.loggerCreator.Create()
	if err != nil {
		panic(errs.Wrap(err, "create logger failed"))
	}
	defaultContextLogger := l.With().Bool("logger_not_in_ctx", true).Logger()
	zerolog.DefaultContextLogger = &defaultContextLogger
	return l
}

func (b *Booter) createDaemons() error {
	b.daemonsMap = make(map[DaemonType]*daemonInfo, len(b.daemonTypes))
	for _, daemonType := range b.daemonTypes {
		d := b.pluginRegistry.Create[Daemon](daemonType)
		if reflects.IsNil(d) {
			return errs.Errorf("nil daemon: %s", daemonType)
		}
		b.daemonsMap[daemonType] = &daemonInfo{
			d:    d,
			done: make(chan struct{}),
		}
	}
	return nil
}

func (b *Booter) configureDaemons(ctx context.Context, cfgMap map[string]any, options *booterOption, l *zerolog.Logger) error {
	for _, daemonType := range b.daemonTypes {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		di := b.daemonsMap[daemonType]
		if cfg := cfgMap[string(daemonType)]; !reflects.IsNil(cfg) {
			b.pluginRegistry.SetCfg(daemonType, di.d, reflect.ValueOf(cfg).Elem().Interface())
		}

		dctx := l.With().Str("daemon", string(daemonType)).Logger().WithContext(ctx)
		if onCreated := options.onCreated[daemonType]; onCreated != nil {
			onCreated(dctx, di.d)
		}
	}
	return nil
}

func (b *Booter) collectAdditionalCfgs() []AdditionalCfg {
	seen := make(map[string]struct{}, len(b.additionalCfgKeys))
	cfgs := make([]AdditionalCfg, 0, len(b.additionalCfgKeys))

	for _, key := range b.additionalCfgKeys {
		seen[key] = struct{}{}
		cfgs = append(cfgs, b.additionalCfgMap[key])
	}

	for _, daemonType := range b.daemonTypes {
		di := b.daemonsMap[daemonType]
		if di == nil {
			continue
		}
		provider, ok := di.d.(AdditionalCfgProvider)
		if !ok {
			continue
		}
		for _, ac := range provider.AdditionalCfgs() {
			if ac.name == "" || ac.ptr == nil || ac.clone == nil {
				panic("invalid additional cfg: use boot.NewAdditionalCfg")
			}
			if slices.Contains(b.daemonTypes, DaemonType(ac.name)) {
				panic("cfg name conflict with daemon: " + ac.name)
			}
			if _, dup := seen[ac.name]; dup {
				panic("duplicate additional cfg name: " + ac.name)
			}
			seen[ac.name] = struct{}{}
			cfgs = append(cfgs, ac)
		}
	}

	return cfgs
}

func (b *Booter) initDaemons(ctx context.Context, l *zerolog.Logger) error {
	var err error
	for _, daemonType := range b.daemonTypes {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		dctx := l.With().Str("daemon", string(daemonType)).Logger().WithContext(ctx)
		di := b.daemonsMap[daemonType]
		if initer, ok := di.d.(initializer); ok {
			err = initer.Init(dctx)
			if err != nil {
				return errs.Wrapf(err, "init daemon failed: %s", daemonType)
			}
		}
	}
	return nil
}

func (b *Booter) runDaemons(ctx context.Context, options *booterOption, l *zerolog.Logger) error {
	for _, daemonType := range b.daemonTypes {
		di := b.daemonsMap[daemonType]
		di.ctx, di.cancel = context.WithCancelCause(context.WithoutCancel(ctx)) // no direct with ctx for stop in order
		di.ctx = l.With().Str("daemon", string(daemonType)).Logger().WithContext(di.ctx)
	}

	allErr := make([]error, len(b.daemonTypes))

	wg := &sync.WaitGroup{}
	for i, daemonType := range b.daemonTypes {
		di := b.daemonsMap[daemonType]
		if b.stopping.Load() {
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
			if cause != nil {
				dl.Info().Err(cause).AnErr("error", e).Msg("daemon canceled")
				return
			}

			if e == nil {
				dl.Error().Msg("daemon done, should not happen")
				allErr[i] = errs.Errorf("daemon done, should not happen: %s", daemonType)
				go b.stopDaemons(daemonDoneError{daemonType}, options.daemonStopTimeout)
				return
			}
			allErr[i] = errs.Wrapf(e, "daemon failed: %s", daemonType)
			dl.Error().Err(e).Msg("daemon failed")
			go b.stopDaemons(daemonFailedError{daemonType}, options.daemonStopTimeout)
		})
	}

	go func() {
		<-ctx.Done()
		b.stopDaemons(context.Cause(ctx), options.daemonStopTimeout)
	}()

	wg.Wait()

	err := errors.Join(allErr...)
	if err == nil && ctx.Err() != nil {
		if signaled, _ := isSignaled(ctx); !signaled {
			return context.Cause(ctx)
		}
	}
	return err
}

func (b *Booter) stopDaemons(cause error, daemonStopTimeout time.Duration) {
	if !b.stopping.CompareAndSwap(false, true) {
		return
	}
	for _, daemonType := range slices.Backward(b.daemonTypes) {
		di := b.daemonsMap[daemonType]
		di.cancel(cause)
		select {
		case <-di.done:
		case <-time.After(daemonStopTimeout):
		}
	}
}

func loadCfgFromFlagsAndEnv(flagParser *flags.Parser) {
	_, err := flagParser.Parse()
	if err != nil {
		panic(errs.ErrToStackString(errs.Wrap(err, "load cfg from flags and env failed")))
	}
}

var readFile = os.ReadFile

func loadCfgFromFile(options *booterOption, cfgMap map[string]any, cfgKeys []string) error {
	cfgPath := options.CfgPath
	if cfgPath == "" {
		return nil
	}

	if !paths.FileExist(cfgPath) {
		return errs.Errorf("cfg file not exists: %s", cfgPath)
	}

	f, err := readFile(cfgPath)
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
	for _, name := range cfgKeys {
		cfg := cfgMap[name]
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

func validateCfg(cfgMap map[string]any, cfgKeys []string) error {
	for _, name := range cfgKeys {
		cfg := cfgMap[name]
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

func (b *Booter) buildCfgMap(options *booterOption, additionalCfgs []AdditionalCfg, clone bool) (map[string]any, []string) {
	cfgMap := make(map[string]any, len(b.daemonTypes)+len(additionalCfgs)+1)
	cfgKeys := make([]string, 0, len(b.daemonTypes)+len(additionalCfgs)+1)

	cfgKeys = append(cfgKeys, options.loggerCfgKey)
	if clone {
		cfgMap[options.loggerCfgKey] = options.cloneLoggerCreator()
	} else {
		options.loggerCreator = reflects.ToPointerIfNot(options.loggerCreator).(LoggerCreator)
		cfgMap[options.loggerCfgKey] = options.loggerCreator
	}

	for _, daemonType := range b.daemonTypes {
		if options.loggerCfgKey == string(daemonType) {
			panic("daemon name conflict with logger cfg key: " + options.loggerCfgKey)
		}

		cfg := b.pluginRegistry.CreateCfg[any](daemonType)
		if cfg == nil {
			continue
		}
		cfgMap[string(daemonType)] = reflects.ToPointerIfNot(cfg)
		cfgKeys = append(cfgKeys, string(daemonType))
	}
	for _, ac := range additionalCfgs {
		if options.loggerCfgKey == ac.name {
			panic("additional cfg name conflict with logger cfg key: " + options.loggerCfgKey)
		}
		if clone {
			cfgMap[ac.name] = ac.clone()
		} else {
			cfgMap[ac.name] = ac.ptr
		}
		cfgKeys = append(cfgKeys, ac.name)
	}
	return cfgMap, cfgKeys
}

func mustBuildFlagParser(options *booterOption, cfgMap map[string]any, cfgKeys []string) *flags.Parser {
	flagParser, err := buildFlagParser(options, cfgMap, cfgKeys)
	if err != nil {
		panic(errs.ErrToStackString(errs.Wrap(err, "build flag parser failed")))
	}
	return flagParser
}

func buildFlagParser(options *booterOption, cfgMap map[string]any, cfgKeys []string) (*flags.Parser, error) {
	var err error
	flagParser := flags.NewParser(nil, flags.Default)
	flagParser.NamespaceDelimiter = "-"
	flagParser.EnvNamespaceDelimiter = "_"

	type flagGroup struct {
		name string
		data any
	}

	groups := make([]flagGroup, 0, len(cfgKeys)+1)
	groups = append(groups, flagGroup{data: options})
	for _, name := range cfgKeys {
		if !reflects.IsStructPointer(cfgMap[name]) {
			continue
		}
		groups = append(groups, flagGroup{name: name, data: cfgMap[name]})
	}

	var g *flags.Group
	for _, grp := range groups {
		namespace := strings.ReplaceAll(grp.name, ".", "_")
		title := "Application Options"
		if namespace != "" {
			title = cases.Title(language.English).String(namespace) + " Options"
		}

		g, err = flagParser.AddGroup(title, "", grp.data)
		if err != nil {
			return nil, errs.Wrapf(err, "add flags failed: %s", grp.name)
		}
		g.Namespace = namespace

		switch {
		case namespace == "":
			g.EnvNamespace = strings.ToUpper(options.envPrefix)
		case options.envPrefix != "":
			g.EnvNamespace = strings.ToUpper(options.envPrefix + flagParser.EnvNamespaceDelimiter + namespace)
		default:
			g.EnvNamespace = strings.ToUpper(namespace)
		}
	}

	return flagParser, nil
}

// Reg registers a daemon on the default Booter.
func Reg[C any](typ DaemonType, creator plugin.Creator[Daemon], cfgCreator plugin.CfgCreator[C]) *Booter {
	return defaultBooter.Reg(typ, creator, cfgCreator)
}

// RegCfg registers a config block on the default Booter.
func RegCfg[C any](name string, cfg *C) *Booter {
	return defaultBooter.RegCfg(name, cfg)
}

// Boot runs the default Booter.
func Boot(ctx context.Context, opt ...Option) error {
	return defaultBooter.Boot(ctx, opt...)
}
