package dbp

import (
	"time"

	"github.com/donkeywon/golib/util/jsons"
)

const (
	DefaultEnableExportMetrics = true
)

type PoolCfg struct {
	Name             string        `json:"name"                yaml:"name"             validate:"required"`
	Type             string        `json:"type"                yaml:"type"             validate:"required"`
	DSN              string        `json:"dsn"                 yaml:"dsn"              validate:"required"`
	MaxIdle          int           `json:"max_idle"            yaml:"maxIdle"`
	MaxOpen          int           `json:"max_open"            yaml:"maxOpen"`
	MaxLifeTime      time.Duration `json:"max_life_time"       yaml:"maxLifeTime"`
	MaxIdleTime      time.Duration `json:"max_idle_time"       yaml:"maxIdleTime"`
	MaxWaitReadyTime time.Duration `json:"max_wait_ready_time" yaml:"maxWaitReadyTime"`
	ReadyQuery       string        `json:"ready_query"         yaml:"readyQuery"`
}

func (pc *PoolCfg) UnmarshalFlag(value string) error {
	return jsons.Unmarshal([]byte(value), pc)
}

func (pc PoolCfg) MarshalFlag() (string, error) {
	redacted := pc
	redacted.DSN = "***"
	bs, err := jsons.Marshal(&redacted)
	if err != nil {
		return "", err
	}
	return string(bs), nil
}

type Cfg struct {
	Pools               []PoolCfg `env:"POOLS"                 env-delim:"\n" yaml:"pools"               long:"pools"                 description:"database connection pools"                                  validate:"required,dive"`
	EnableExportMetrics bool      `env:"ENABLE_EXPORT_METRICS"                yaml:"enableExportMetrics" long:"enable-export-metrics" description:"export database conn pool metrics with prometheus protocol"`
}

func NewCfg() Cfg {
	return Cfg{
		EnableExportMetrics: DefaultEnableExportMetrics,
	}
}
