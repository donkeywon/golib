package svcd

import (
	"context"
	"fmt"
	"reflect"
	"strings"

	"github.com/donkeywon/golib/boot"
	"github.com/donkeywon/golib/errs"
	"github.com/donkeywon/golib/plugin"
	"github.com/donkeywon/golib/util/reflects"
)

func init() {
	boot.RegCfgProvider(defaultSvcd)
}

const DaemonTypeSvcd boot.DaemonType = "svcd"

type Namespace string
type Module string
type Name string

const initSize = 64

var defaultSvcd = newSvcd()

var _ boot.AdditionalCfgProvider = (*Svcd)(nil)

type Svcd struct {
	cfg Cfg

	svcFQNs        []string
	svcCreatorsMap map[string]plugin.Creator[Svc]
	svcMap         map[string]Svc
	svcCfgs        map[string]boot.AdditionalCfg
	svcCfgSetters  map[string]func(s Svc)
}

func Default() boot.Daemon {
	return defaultSvcd
}

func newSvcd() *Svcd {
	return &Svcd{
		svcFQNs:        make([]string, 0, initSize),
		svcCreatorsMap: make(map[string]plugin.Creator[Svc], initSize),
		svcMap:         make(map[string]Svc, initSize),
		svcCfgs:        make(map[string]boot.AdditionalCfg, initSize),
		svcCfgSetters:  make(map[string]func(s Svc), initSize),
	}
}

func (s *Svcd) AdditionalCfgs() []boot.AdditionalCfg {
	cfgs := make([]boot.AdditionalCfg, 0, len(s.svcCfgs))
	for _, fqn := range s.svcFQNs {
		if cfg, ok := s.svcCfgs[fqn]; ok {
			cfgs = append(cfgs, cfg)
		}
	}
	return cfgs
}

func (s *Svcd) Init(ctx context.Context) error {
	for _, fqn := range s.svcFQNs {
		creator := s.svcCreatorsMap[fqn]

		ins := creator()
		if reflects.IsNil(ins) {
			return errs.Errorf("nil svc: %s", fqn)
		}

		err := ins.Init(ctx)
		if err != nil {
			return errs.Wrapf(err, "init svc failed: %s", fqn)
		}

		s.svcMap[fqn] = ins
		if setter, hasCfg := s.svcCfgSetters[fqn]; hasCfg {
			setter(ins)
		}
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

func (s *Svcd) Reg[C any](ns Namespace, m Module, n Name, creator plugin.Creator[Svc], cfgCreator plugin.CfgCreator[C]) {
	validate(ns, m, n, creator, cfgCreator)

	fqn := buildFQN(ns, m, n)
	if _, exists := s.svcCreatorsMap[fqn]; !exists {
		s.svcFQNs = append(s.svcFQNs, fqn)
	}
	s.svcCreatorsMap[fqn] = creator

	if cfgCreator != nil {
		cfg := cfgCreator()
		cfgPtr := &cfg
		s.svcCfgs[fqn] = boot.NewAdditionalCfg(fqn, cfgPtr)
		s.svcCfgSetters[fqn] = func(ins Svc) { plugin.SetCfg(ins, *cfgPtr) }
	} else {
		delete(s.svcCfgs, fqn)
		delete(s.svcCfgSetters, fqn)
	}
}

func Get[S Svc](ns Namespace, m Module, n Name) S {
	return defaultSvcd.Get[S](ns, m, n)
}

func Reg[C any](ns Namespace, m Module, n Name, creator plugin.Creator[Svc], cfgCreator plugin.CfgCreator[C]) {
	defaultSvcd.Reg[C](ns, m, n, creator, cfgCreator)
}

func buildFQN(ns Namespace, m Module, n Name) string {
	return fmt.Sprintf("%s.%s.%s", ns, m, n)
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
