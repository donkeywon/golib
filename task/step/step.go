package step

import (
	"context"
	"encoding/json/v2"

	"github.com/donkeywon/golib/errs"
	"github.com/donkeywon/golib/kvs"
	"github.com/donkeywon/golib/plugin"
	"github.com/donkeywon/golib/util/yamls"
	"github.com/goccy/go-yaml"
	"github.com/tidwall/gjson"
)

type Type string

var (
	yamlTypePath, _ = yaml.PathString("$.type")
	yamlCfgPath, _  = yaml.PathString("$.cfg")
)

type Cfg struct {
	Type Type `json:"type" validate:"required" yaml:"type"`
	Cfg  any  `json:"cfg"  validate:"required" yaml:"cfg"`
}

type stepCfgOnlyCfg struct {
	Cfg any `json:"cfg" yaml:"cfg"`
}

func (c *Cfg) UnmarshalJSON(data []byte) error {
	typ := gjson.GetBytes(data, "type")
	if !typ.Exists() {
		return errs.Errorf("empty step type")
	}
	if typ.Type != gjson.String {
		return errs.Errorf("invalid step type")
	}
	c.Type = Type(typ.Str)

	cv := stepCfgOnlyCfg{}
	cv.Cfg = plugin.CreateCfg[any](c.Type)
	if cv.Cfg == nil {
		return nil
	}
	err := json.Unmarshal(data, &cv)
	if err != nil {
		return err
	}
	c.Cfg = cv.Cfg
	return nil
}

func (c *Cfg) UnmarshalYAML(data []byte) error {
	var err error
	c.Type, c.Cfg, err = yamls.CustomUnmarshal[Type](data)
	return err
}

type Step interface {
	kvs.KVS[string, any]
	Run(context.Context) error
}
