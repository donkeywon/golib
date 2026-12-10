package httpd

import (
	"net/http"
	"time"
)

const (
	DefaultWriteTimeout      = 30 * time.Second
	DefaultReadTimeout       = 60 * time.Second
	DefaultReadHeaderTimeout = 5 * time.Second
	DefaultIdleTimeout       = 30 * time.Second
	DefaultShutdownTimeout   = 10 * time.Second
)

type Cfg struct {
	Addr              string        `env:"ADDR"                long:"addr"                yaml:"addr"              validate:"required" description:"http listen address"`
	WriteTimeout      time.Duration `env:"WRITE_TIMEOUT"       long:"write-timeout"       yaml:"writeTimeout"      validate:"gte=0"    description:"maximum duration before timing out writes of the response. A zero or negative value means no timeout."`
	ReadTimeout       time.Duration `env:"READ_TIMEOUT"        long:"read-timeout"        yaml:"readTimeout"       validate:"gte=0"    description:"maximum duration for reading the entire request, including the body. A zero or negative value means no timeout."`
	ReadHeaderTimeout time.Duration `env:"READ_HEADER_TIMEOUT" long:"read-header-timeout" yaml:"readHeaderTimeout" validate:"gt=0"     description:"the amount of time allowed to read request headers"`
	IdleTimeout       time.Duration `env:"IDLE_TIMEOUT"        long:"idle-timeout"        yaml:"idleTimeout"       validate:"gt=0"     description:"maximum amount of time to wait for the next request when keep-alives are enabled"`
	ShutdownTimeout   time.Duration `env:"SHUTDOWN_TIMEOUT"    long:"shutdown-timeout"    yaml:"shutdownTimeout"   validate:"gt=0"     description:"maximum duration for shutting down"`
}

func NewCfg() Cfg {
	return Cfg{
		WriteTimeout:      DefaultWriteTimeout,
		ReadTimeout:       DefaultReadTimeout,
		ReadHeaderTimeout: DefaultReadHeaderTimeout,
		IdleTimeout:       DefaultIdleTimeout,
		ShutdownTimeout:   DefaultShutdownTimeout,
	}
}

func (cfg Cfg) buildHTTPServer() *http.Server {
	return &http.Server{
		Addr:              cfg.Addr,
		ReadTimeout:       cfg.ReadTimeout,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
	}
}
