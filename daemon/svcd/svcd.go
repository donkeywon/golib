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

type Registry struct {
	fqns        []string
	creators    map[string]plugin.Creator[Svc]
	cfgCreators map[string]cfgAndSetterCreator
	version     uint64
}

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

type Svcd struct {
	cfg Cfg
	reg *Registry

	svcMap     map[string]Svc
	cfgSetters map[string]func(Svc)

	cachedCfgs []boot.AdditionalCfg
	cachedVer  uint64
}

func New() boot.Daemon {
	return NewWithRegistry(defaultRegistry)
}

func NewWithRegistry(reg *Registry) *Svcd {
	if reg == nil {
		panic("nil svcd registry")
	}
	return &Svcd{
		reg: reg,
	}
}

func (s *Svcd) AdditionalCfgs() []boot.AdditionalCfg {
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

func (s *Svcd) WithRegistry(reg *Registry) *Svcd {
	s.reg = reg
	s.cfgSetters, s.cachedCfgs, s.cachedVer = nil, nil, 0
	return s
}

func (s *Svcd) Init(ctx context.Context) error {
	l := zerolog.Ctx(ctx)
	s.svcMap = make(map[string]Svc, len(s.reg.fqns))

	useCached := s.cfgSetters != nil && s.cachedVer == s.reg.version
	for _, fqn := range s.reg.fqns {
		creator := s.reg.creators[fqn]

		ins := creator()
		if reflects.IsNil(ins) {
			return errs.Errorf("nil svc: %s", fqn)
		}

		if useCached {
			if setter, hasCfg := s.cfgSetters[fqn]; hasCfg {
				setter(ins)
			}
		} else if factory, hasCfg := s.reg.cfgCreators[fqn]; hasCfg {
			_, defaultSetter := factory()
			defaultSetter(ins)
		}

		sctx := l.With().Str("svc", fqn).Logger().WithContext(ctx)
		if err := ins.Init(sctx); err != nil {
			return errs.Wrapf(err, "init svc failed: %s", fqn)
		}

		s.svcMap[fqn] = ins
	}

	return nil
}

func (s *Svcd) SetCfg(cfg Cfg) {
	s.cfg = cfg
}

func (s *Svcd) Run(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func (s *Svcd) Get[S Svc](ns Namespace, m Module, n Name) S {
	fqn := buildFQN(ns, m, n)
	ins, exists := s.svcMap[fqn]
	if !exists {
		panic(fmt.Errorf("svc not exists, register first or incorrect dependencies order, FQN: %s", fqn))
	}

	svcIns, ok := ins.(S)
	if !ok {
		panic(fmt.Errorf("svc %s is not type of %s", fqn, reflect.TypeFor[S]()))
	}

	return svcIns
}

func Get[S Svc](ctx context.Context, ns Namespace, m Module, n Name) S {
	return boot.FromCtx(ctx).Get[*Svcd](DaemonTypeSvcd).Get[S](ns, m, n)
}

func Reg[C any](ns Namespace, m Module, n Name, creator plugin.Creator[Svc], cfgCreator plugin.CfgCreator[C]) {
	defaultRegistry.Reg[C](ns, m, n, creator, cfgCreator)
}

func buildFQN(ns Namespace, m Module, n Name) string {
	return string(ns) + "." + string(m) + "." + string(n)
}

func validate[C any](ns Namespace, m Module, n Name, creator plugin.Creator[Svc], cfgCreator plugin.CfgCreator[C]) {
	if creator == nil {
		panic("nil svc creator")
	}

	if strings.Contains(string(ns), ".") || strings.Contains(string(m), ".") || strings.Contains(string(n), ".") {
		panic("namespace or module or name must not contain dot(.) character")
	}
	if string(ns) == "" {
		panic("empty svc namespace")
	}
	if string(m) == "" {
		panic("empty svc module")
	}
	if string(n) == "" {
		panic("empty svc name")
	}
	if cfgCreator != nil && reflect.TypeFor[C]().Kind() != reflect.Struct {
		panic(fmt.Sprintf("svc cfg creator return non-struct type, FQN: %s.%s.%s", ns, m, n))
	}
}
