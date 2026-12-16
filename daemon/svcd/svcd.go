package svcd

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/donkeywon/golib/boot"
	"github.com/donkeywon/golib/errs"
	"github.com/donkeywon/golib/plugin"
	"github.com/donkeywon/golib/util/reflects"
	"github.com/rs/zerolog"
)

const DaemonTypeSvcd boot.DaemonType = "svcd"

type Namespace string
type Module string
type Name string

const initSize = 64

var defaultRegistry = NewRegistry()

var (
	_ boot.Daemon                = (*Svcd)(nil)
	_ boot.AdditionalCfgProvider = (*Svcd)(nil)
)

type cfgAndSetterCreator func() (boot.AdditionalCfg, func(Svc))

// Registry holds the registered services and their config creators.
type Registry struct {
	fqns        []string
	creators    map[string]plugin.Creator[Svc]
	cfgCreators map[string]cfgAndSetterCreator
	version     uint64
}

// NewRegistry creates an empty registry.
func NewRegistry() *Registry {
	return &Registry{
		fqns:        make([]string, 0, initSize),
		creators:    make(map[string]plugin.Creator[Svc], initSize),
		cfgCreators: make(map[string]cfgAndSetterCreator, initSize),
	}
}

func DefaultRegistry() *Registry {
	return defaultRegistry
}

func (r *Registry) Clone() *Registry {
	return &Registry{
		fqns:        slices.Clone(r.fqns),
		creators:    maps.Clone(r.creators),
		cfgCreators: maps.Clone(r.cfgCreators),
		version:     r.version,
	}
}

func (r *Registry) Reg[C any](ns Namespace, m Module, n Name, creator plugin.Creator[Svc], cfgCreator plugin.CfgCreator[C]) {
	validate(ns, m, n, creator, cfgCreator)

	fqn := buildFQN(ns, m, n)
	if _, exists := r.creators[fqn]; !exists {
		r.fqns = append(r.fqns, fqn)
	}
	r.creators[fqn] = creator

	if cfgCreator != nil {
		r.cfgCreators[fqn] = func() (boot.AdditionalCfg, func(Svc)) {
			cfg := cfgCreator()
			cfgPtr := &cfg
			return boot.NewAdditionalCfg(fqn, cfgPtr), func(ins Svc) {
				plugin.SetCfg(ins, *cfgPtr)
			}
		}
	} else {
		delete(r.cfgCreators, fqn)
	}

	r.version++
}

type initAbortError struct {
	err error
}

func (e initAbortError) Error() string { return e.err.Error() }
func (e initAbortError) Unwrap() error { return e.err }

type initSession struct {
	ctx      context.Context
	cfgReady bool
	stack    []string
	abortErr error
}

// Svcd is the daemon that owns a registry and initializes the services.
type Svcd struct {
	cfg Cfg
	reg *Registry

	svcMap     map[string]Svc
	cfgSetters map[string]func(Svc)

	cachedCfgs []boot.AdditionalCfg
	cachedVer  uint64

	initSess *initSession
}

func New() boot.Daemon {
	return NewWithRegistry(defaultRegistry)
}

// NewWithRegistry creates a Svcd backed by reg.
func NewWithRegistry(reg *Registry) *Svcd {
	if reg == nil {
		panic("nil svcd registry")
	}
	return &Svcd{
		reg: reg,
	}
}

func (s *Svcd) SetCfg(cfg Cfg) {
	s.cfg = cfg
}

func (s *Svcd) Run(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func (s *Svcd) cfgsReady() bool {
	return s.cfgSetters != nil && s.cachedVer == s.reg.version
}

func (s *Svcd) AdditionalCfgs() []boot.AdditionalCfg {
	if s.cfgsReady() {
		return slices.Clone(s.cachedCfgs)
	}

	if s.cfgSetters != nil && s.cachedVer == s.reg.version {
		return slices.Clone(s.cachedCfgs)
	}

	s.cfgSetters = make(map[string]func(Svc), len(s.reg.cfgCreators))
	cfgs := make([]boot.AdditionalCfg, 0, len(s.reg.cfgCreators))
	for _, fqn := range s.reg.fqns {
		factory, ok := s.reg.cfgCreators[fqn]
		if !ok {
			continue
		}
		ac, setter := factory()
		s.cfgSetters[fqn] = setter
		cfgs = append(cfgs, ac)
	}

	s.cachedCfgs, s.cachedVer = cfgs, s.reg.version
	return slices.Clone(cfgs)
}

func (s *Svcd) Init(ctx context.Context) (err error) {
	s.svcMap = make(map[string]Svc, len(s.reg.fqns))
	s.initSess = &initSession{
		ctx:      ctx,
		cfgReady: s.cfgsReady(),
	}
	defer func() {
		s.initSess = nil
		if p := recover(); p != nil {
			switch e := p.(type) {
			case initAbortError:
				err = e.err
			case error:
				err = e
			default:
				panic(p)
			}
		}
	}()

	for _, fqn := range s.reg.fqns {
		if _, err = s.initOne(fqn); err != nil {
			return err
		}
	}
	return nil
}

func (s *Svcd) initOne(fqn string) (Svc, error) {
	sess := s.initSess
	if ins, done := s.svcMap[fqn]; done {
		return ins, nil
	}
	if err := sess.ctx.Err(); err != nil {
		return nil, err
	}
	if idx := slices.Index(sess.stack, fqn); idx >= 0 {
		cycle := append(slices.Clone(sess.stack[idx:]), fqn)
		return nil, errs.Errorf("cycle dep: %s", strings.Join(cycle, " -> "))
	}

	creator := s.reg.creators[fqn]
	if creator == nil {
		return nil, errs.Errorf("svc not registered: %s", fqn)
	}

	sess.stack = append(sess.stack, fqn)
	defer func() {
		sess.stack = sess.stack[:len(sess.stack)-1]
	}()

	ins := creator()
	if reflects.IsNil(ins) {
		return nil, errs.Errorf("nil svc: %s", fqn)
	}

	if sess.cfgReady {
		if setter, hasCfg := s.cfgSetters[fqn]; hasCfg {
			setter(ins)
		}
	} else if factory, hasCfg := s.reg.cfgCreators[fqn]; hasCfg {
		_, defaultSetter := factory()
		defaultSetter(ins)
	}

	sctx := zerolog.Ctx(sess.ctx).With().Str("svc", fqn).Logger().WithContext(sess.ctx)
	if err := ins.Init(sctx); err != nil {
		return nil, errs.Wrapf(err, "init svc failed: %s", fqn)
	}
	if sess.abortErr != nil {
		return nil, sess.abortErr
	}

	s.svcMap[fqn] = ins
	return ins, nil
}

// Get returns the service, lazily initializing it (and its dependencies) when called
// during Init.
func (s *Svcd) Get[S Svc](ns Namespace, m Module, n Name) S {
	fqn := buildFQN(ns, m, n)
	ins, exists := s.svcMap[fqn]
	if !exists {
		if s.initSess == nil {
			if s.reg.creators[fqn] == nil {
				panic(fmt.Errorf("svc not registered: %s", fqn))
			}
			panic(fmt.Errorf("svc not initialized: %s", fqn))
		}
		var err error
		ins, err = s.initOne(fqn)
		if err != nil {
			s.initSess.abortErr = err
			panic(initAbortError{err: err})
		}
	}

	svcIns, ok := ins.(S)
	if !ok {
		panic(fmt.Errorf("svc %s is not type of %s", fqn, reflect.TypeFor[S]()))
	}
	return svcIns
}

// Get looks up the Svcd daemon in ctx and returns the named service from it.
func Get[S Svc](ctx context.Context, ns Namespace, m Module, n Name) S {
	return boot.FromCtx(ctx).Get[*Svcd](DaemonTypeSvcd).Get[S](ns, m, n)
}

// Reg registers a service on the default registry.
func Reg[C any](ns Namespace, m Module, n Name, creator plugin.Creator[Svc], cfgCreator plugin.CfgCreator[C]) {
	defaultRegistry.Reg(ns, m, n, creator, cfgCreator)
}

func buildFQN(ns Namespace, m Module, n Name) string {
	switch {
	case ns != "" && m != "":
		return string(ns) + "." + string(m) + "." + string(n)
	case m != "":
		return string(m) + "." + string(n)
	default:
		return string(n)
	}
}

func validate[C any](ns Namespace, m Module, n Name, creator plugin.Creator[Svc], cfgCreator plugin.CfgCreator[C]) {
	if creator == nil {
		panic("nil svc creator")
	}
	if strings.Contains(string(ns), ".") || strings.Contains(string(m), ".") || strings.Contains(string(n), ".") {
		panic("namespace or module or name must not contain dot(.) character")
	}
	if n == "" {
		panic("empty svc name")
	}
	if ns != "" && m == "" {
		panic("empty svc module when namespace is set")
	}
	if cfgCreator != nil && reflect.TypeFor[C]().Kind() != reflect.Struct {
		panic(fmt.Sprintf("svc cfg creator return non-struct type, FQN: %s.%s.%s", ns, m, n))
	}
}
