package ratelimit

import (
	"context"
	"encoding/json/v2"
	"io"
	"time"

	"github.com/donkeywon/golib/errs"
	"github.com/donkeywon/golib/plugin"
	"github.com/donkeywon/golib/util/yamls"
	"github.com/goccy/go-yaml"
	"github.com/tidwall/gjson"
)

var (
	yamlTypePath, _ = yaml.PathString("$.type")
	yamlCfgPath, _  = yaml.PathString("$.cfg")
)

type RxTxRateLimiter interface {
	io.Closer
	Init(ctx context.Context) error
	RxWaitN(ctx context.Context, n int, timeout time.Duration) error
	TxWaitN(ctx context.Context, n int, timeout time.Duration) error
}

type Type string

type Cfg struct {
	Type Type `json:"type" yaml:"type"`
	Cfg  any  `json:"cfg"  yaml:"cfg"`
}

type rateLimiterCfgOnlyCfg struct {
	Cfg any `json:"cfg" yaml:"cfg"`
}

func (c *Cfg) UnmarshalJSON(data []byte) error {
	typ := gjson.GetBytes(data, "type")
	if !typ.Exists() {
		return errs.Errorf("empty ratelimiter type")
	}
	if typ.Type != gjson.String {
		return errs.Errorf("invalid ratelimiter type")
	}
	c.Type = Type(typ.Str)

	cv := rateLimiterCfgOnlyCfg{}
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
