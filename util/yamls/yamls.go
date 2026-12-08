package yamls

import (
	"errors"
	"reflect"

	"github.com/donkeywon/golib/errs"
	"github.com/donkeywon/golib/plugin"
	"github.com/donkeywon/golib/util/reflects"
	"github.com/goccy/go-yaml"
	"github.com/goccy/go-yaml/ast"
	"github.com/goccy/go-yaml/parser"
)

var (
	yamlTypePath, _ = yaml.PathString("$.type")
	yamlCfgPath, _  = yaml.PathString("$.cfg")
)

func CustomUnmarshal[T ~string](data []byte) (T, any, error) {
	var typ T
	af, err := parser.ParseBytes(data, 0)
	if err != nil {
		return typ, nil, errs.Wrapf(err, "parse cfg yaml failed")
	}

	typeNode, err := yamlTypePath.FilterFile(af)
	if err != nil {
		return typ, nil, errs.Wrapf(err, "get type from cfg yaml failed")
	}
	if typeNode.Type() != ast.StringType {
		return typ, nil, errs.Errorf("invalid Type of type field in cfg yaml: %s", typeNode.Type().String())
	}
	var typStr string
	if err = yaml.NodeToValue(typeNode, &typStr); err != nil {
		return typ, nil, errs.Wrapf(err, "decode type in cfg yaml failed")
	}
	if typStr == "" {
		return typ, nil, errs.Errorf("empty type field value in cfg yaml")
	}
	typ = T(typStr)

	cfg := plugin.CreateCfg[any](typ)
	if cfg == nil {
		return typ, nil, nil
	}

	cfgNode, err := yamlCfgPath.FilterFile(af)
	if errors.Is(err, yaml.ErrNotFoundNode) {
		return typ, cfg, nil
	}
	if err != nil {
		return typ, cfg, errs.Wrapf(err, "get cfg in cfg yaml failed")
	}
	if cfgNode == nil || cfgNode.Type() == ast.NullType {
		return typ, cfg, nil
	}

	cfgPtr := reflects.ToPointerIfNot(cfg)
	if err = yaml.NodeToValue(cfgNode, cfgPtr); err != nil {
		return typ, cfg, errs.Wrapf(err, "decode cfg in cfg yaml failed")
	}
	return typ, reflect.ValueOf(cfgPtr).Elem().Interface(), nil
}
