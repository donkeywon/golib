package metricsd

import (
	"context"
	"net/http"
	"strings"

	"github.com/VictoriaMetrics/metrics"
	"github.com/donkeywon/golib/boot"
	"github.com/donkeywon/golib/daemon/httpd"
	"github.com/rs/zerolog"
)

const (
	DaemonTypeMetricsd boot.DaemonType = "metricsd"

	prometheusContentType = "text/plain; version=0.0.4; charset=utf-8"
)

var _ Metricsd = (*metricsd)(nil)

type Metricsd interface {
	boot.Daemon
	SetGauge(string, float64)
	AddGauge(string, float64)
	IncGauge(string)
	DecGauge(string)
	IncCounter(string)
	AddCounter(string, int)
	AddCounterInt64(string, int64)
	Metrics() *metrics.Set
}

type metricsd struct {
	cfg Cfg

	set   *metrics.Set
	httpd httpd.HTTPd
	l     *zerolog.Logger
}

func New() boot.Daemon {
	return &metricsd{
		set: metrics.NewSet(),
	}
}

func (p *metricsd) Init(ctx context.Context) error {
	p.l = zerolog.Ctx(ctx)
	if p.set == nil {
		p.set = metrics.NewSet()
	}

	p.httpd = boot.FromCtx(ctx).Get[httpd.HTTPd](httpd.DaemonTypeHTTPd)
	p.httpd.Handle(normalizeEndpointPath(p.cfg.HTTPEndpointPath), http.HandlerFunc(p.httpHandler))

	return nil
}

func (p *metricsd) Run(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func (p *metricsd) SetCfg(cfg Cfg) {
	p.cfg = cfg
}

func (p *metricsd) SetGauge(name string, v float64) {
	p.set.GetOrCreateGauge(name, nil).Set(v)
}

func (p *metricsd) AddGauge(name string, v float64) {
	p.set.GetOrCreateGauge(name, nil).Add(v)
}

func (p *metricsd) IncGauge(name string) {
	p.set.GetOrCreateGauge(name, nil).Inc()
}

func (p *metricsd) DecGauge(name string) {
	p.set.GetOrCreateGauge(name, nil).Dec()
}

func (p *metricsd) IncCounter(name string) {
	p.set.GetOrCreateCounter(name).Inc()
}

func (p *metricsd) AddCounter(name string, v int) {
	p.set.GetOrCreateCounter(name).Add(v)
}

func (p *metricsd) AddCounterInt64(name string, v int64) {
	p.set.GetOrCreateCounter(name).AddInt64(v)
}

func (p *metricsd) Metrics() *metrics.Set {
	return p.set
}

func (p *metricsd) httpHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", prometheusContentType)
	p.set.WritePrometheus(w)
	if p.cfg.EnableProcCollector {
		metrics.WriteProcessMetrics(w)
	}
	if p.cfg.EnableFDCollector {
		metrics.WriteFDMetrics(w)
	}
}

func normalizeEndpointPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return DefaultHTTPEndpointPath
	}
	if !strings.HasPrefix(path, "/") {
		return "/" + path
	}
	return path
}
