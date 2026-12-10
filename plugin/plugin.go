package plugin

import (
	"fmt"
	"reflect"

	"github.com/donkeywon/golib/util/reflects"
)

type Creator[P Plugin] func() P
type CfgCreator[C any] func() C

type Type string

type CfgSetter[C any] interface {
	SetCfg(C)
}

type Plugin any

var defaultRegistry = NewRegistry()

type Registry struct {
	pluginCreators    map[any]func() any
	pluginCfgCreators map[any]func() any
	pluginCfgSetters  map[any]func(p any, cfg any)
}

func NewRegistry() *Registry {
	return &Registry{
		pluginCreators:    make(map[any]func() any),
		pluginCfgCreators: make(map[any]func() any),
		pluginCfgSetters:  make(map[any]func(p any, cfg any)),
	}
}

func (r *Registry) Reg[P Plugin, C any](typ any, creator Creator[P], cfgCreator CfgCreator[C]) {
	validate(typ, creator, cfgCreator)

	r.pluginCreators[typ] = func() any { return creator() }
	if cfgCreator != nil {
		r.pluginCfgCreators[typ] = func() any { return cfgCreator() }

		r.pluginCfgSetters[typ] = func(p any, cfgAny any) {
			if reflects.IsNil(cfgAny) {
				return
			}

			switch c := cfgAny.(type) {
			case C:
				SetCfg(p, c)
			case *C:
				if reflects.IsNil(p) {
					panic(fmt.Sprintf("nil plugin: %#v", p))
				}
				if sp, ok := p.(CfgSetter[*C]); ok {
					sp.SetCfg(c)
					return
				}
				SetCfg(p, *c)
			default:
				want := reflect.TypeFor[C]()
				panic(fmt.Sprintf("plugin cfg type mismatch: want %v or *%v, got %T (type: %+v)", want, want, cfgAny, typ))
			}
		}
	} else {
		delete(r.pluginCfgCreators, typ)
		delete(r.pluginCfgSetters, typ)
	}
}

func validate[P Plugin, C any](typ any, creator Creator[P], cfgCreator CfgCreator[C]) {
	if creator == nil {
		panic(fmt.Sprintf("nil plugin creator: %v", typ))
	}
	if typ == nil {
		panic("nil plugin type")
	}
	if !reflect.TypeOf(typ).Comparable() {
		panic(fmt.Sprintf("non-comparable plugin type: %#v", typ))
	}
	if cfgCreator != nil {
		if reflect.TypeFor[C]().Kind() != reflect.Struct {
			panic(fmt.Sprintf("plugin cfg creator return non-struct type: %v", typ))
		}
	}
	// allow duplicate reg for replacing or testing
	// _, exists := _pluginCreators[typ]
	// if exists {
	// 	panic("duplicate reg")
	// }
}

func (r *Registry) CreateWithCfg[P Plugin, C any](typ any, cfg C) P {
	p := r.Create[P](typ)
	r.SetCfg(typ, p, cfg)
	return p
}

func (r *Registry) SetCfg[C any](typ any, p any, cfg C) {
	if cfgSetter, ok := r.pluginCfgSetters[typ]; ok {
		cfgSetter(p, cfg)
	} else if !reflects.IsNil(cfg) {
		SetCfg(p, cfg)
	}
}

func (r *Registry) CreateCfg[C any](typ any) C {
	var zero C
	f, exists := r.pluginCfgCreators[typ]
	if !exists {
		return zero
	}

	c := f()
	cc, ok := c.(C)
	if !ok {
		panic(fmt.Sprintf("plugin cfg type mismatch: want %v, got %v (type: %+v)", reflect.TypeFor[C](), reflect.TypeOf(c), typ))
	}
	return cc
}

func (r *Registry) Create[P Plugin](typ any) P {
	f, exists := r.pluginCreators[typ]
	if !exists {
		panic(fmt.Sprintf("plugin not exists: %+v", typ))
	}

	p := f()
	pp, ok := p.(P)
	if !ok {
		panic(fmt.Sprintf("plugin type mismatch: want %v, got %v (type: %+v)", reflect.TypeFor[P](), reflect.TypeOf(p), typ))
	}

	return pp
}

func setCfgReflect(p any, cfg any) {
	if p == nil || cfg == nil {
		return
	}
	pValue := reflect.ValueOf(p)
	if pValue.Kind() != reflect.Pointer {
		panic(fmt.Sprintf("plugin is not CfgSetter[%T] or pointer: %T", cfg, p))
	}
	if pValue.IsNil() {
		panic(fmt.Sprintf("nil plugin: %#v", p))
	}
	if reflects.IsNil(cfg) {
		return
	}

	cfgRV := reflect.ValueOf(cfg)
	if m := pValue.MethodByName("SetCfg"); m.IsValid() {
		mt := m.Type()
		if mt.NumIn() == 1 && mt.NumOut() == 0 {
			inType := mt.In(0)
			switch {
			case cfgRV.Type().AssignableTo(inType):
				m.Call([]reflect.Value{cfgRV})
				return
			case inType.Kind() == reflect.Pointer && cfgRV.Type().AssignableTo(inType.Elem()):
				ptr := reflect.New(inType.Elem())
				ptr.Elem().Set(cfgRV)
				m.Call([]reflect.Value{ptr})
				return
			case cfgRV.Kind() == reflect.Pointer && cfgRV.Elem().Type().AssignableTo(inType):
				m.Call([]reflect.Value{cfgRV.Elem()})
				return
			}
		}
	}

	if pValue.Elem().Kind() != reflect.Struct {
		panic(fmt.Sprintf("non-struct-pointer plugin: %#v", p))
	}

	for _, field := range pValue.Elem().Fields() {
		if field.CanSet() && field.Type() == cfgRV.Type() {
			field.Set(cfgRV)
			return
		}
	}
	panic(fmt.Sprintf("plugin has no exported cfg field or SetCfg method: %T has no %T field or SetCfg(%T) method", p, cfg, cfg))
}

func SetCfg[C any](p any, cfg C) {
	if reflects.IsNil(p) {
		panic("nil plugin")
	}
	if sp, ok := p.(CfgSetter[C]); ok {
		sp.SetCfg(cfg)
		return
	}
	if sp, ok := p.(CfgSetter[*C]); ok {
		sp.SetCfg(&cfg)
		return
	}
	if sp, ok := p.(CfgSetter[any]); ok {
		sp.SetCfg(cfg)
		return
	}

	setCfgReflect(p, cfg)
}

func Reg[P Plugin, C any](typ any, creator Creator[P], cfgCreator CfgCreator[C]) {
	defaultRegistry.Reg(typ, creator, cfgCreator)
}

func CreateWithCfg[P Plugin, C any](typ any, cfg C) P {
	return defaultRegistry.CreateWithCfg[P](typ, cfg)
}
func CreateCfg[C any](typ any) C {
	return defaultRegistry.CreateCfg[C](typ)
}
func Create[P Plugin](typ any) P {
	return defaultRegistry.Create[P](typ)
}
