package profd

import (
	"context"
	"crypto/subtle"
	"net"
	"net/http"
	"net/http/pprof"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/arl/statsviz"
	"github.com/donkeywon/golib/boot"
	"github.com/donkeywon/golib/daemon/httpd"
	"github.com/donkeywon/golib/errs"
	"github.com/felixge/fgprof"
	"github.com/google/gops/agent"
	"github.com/maruel/panicparse/v2/stack/webstack"
	"github.com/rs/zerolog"
)

const DaemonTypeProfd boot.DaemonType = "profd"

var _ Profd = (*profd)(nil)

type Profd interface {
	boot.Daemon
}

type profd struct {
	*zerolog.Logger

	cfg Cfg

	prettystackMu       sync.Mutex
	prettystackLastTime time.Time

	statsvizServer *statsviz.Server

	httpd httpd.HTTPd
}

func New() boot.Daemon {
	return &profd{}
}

func (p *profd) Init(ctx context.Context) error {
	p.Logger = zerolog.Ctx(ctx)

	prefix := normalizePrefix(p.cfg.HTTPURLPrefix)

	if p.cfg.EnableStatsViz || p.cfg.EnableWebProf || p.cfg.EnableWebPrettyTrace {
		p.httpd = boot.FromCtx(ctx).Get[httpd.HTTPd](httpd.DaemonTypeHTTPd)
	}

	var err error
	if p.cfg.EnableStatsViz {
		statsvizRoot := prefix + "/debug/statsviz"
		p.statsvizServer, err = statsviz.NewServer(statsviz.Root(statsvizRoot))
		if err != nil {
			return errs.Wrap(err, "init statsviz failed")
		}
		p.httpd.Handle(statsvizRoot+"/", p.midSecure(p.statsvizServer.Index()))
		p.httpd.Handle(statsvizRoot+"/ws", p.midSecure(p.statsvizServer.Ws()))
	}

	if p.cfg.EnableWebProf {
		pprofIndex := http.HandlerFunc(pprof.Index)
		if prefix != "" {
			pprofIndex = http.StripPrefix(prefix, pprofIndex).ServeHTTP
		}

		p.httpd.Handle(prefix+"/debug/pprof/", p.midSecure(pprofIndex))
		p.httpd.Handle(prefix+"/debug/pprof/cmdline", p.midSecure(pprof.Cmdline))
		p.httpd.Handle(prefix+"/debug/pprof/profile", p.midSecure(pprof.Profile))
		p.httpd.Handle(prefix+"/debug/pprof/symbol", p.midSecure(pprof.Symbol))
		p.httpd.Handle(prefix+"/debug/pprof/trace", p.midSecure(pprof.Trace))
		p.httpd.Handle(prefix+"/debug/pprof/allocs", p.midSecure(pprof.Handler("allocs").ServeHTTP))
		p.httpd.Handle(prefix+"/debug/pprof/block", p.midSecure(pprof.Handler("block").ServeHTTP))
		p.httpd.Handle(prefix+"/debug/pprof/goroutine", p.midSecure(pprof.Handler("goroutine").ServeHTTP))
		p.httpd.Handle(prefix+"/debug/pprof/goroutineleak", p.midSecure(pprof.Handler("goroutineleak").ServeHTTP))
		p.httpd.Handle(prefix+"/debug/pprof/heap", p.midSecure(pprof.Handler("heap").ServeHTTP))
		p.httpd.Handle(prefix+"/debug/pprof/mutex", p.midSecure(pprof.Handler("mutex").ServeHTTP))
		p.httpd.Handle(prefix+"/debug/pprof/threadcreate", p.midSecure(pprof.Handler("threadcreate").ServeHTTP))

		p.httpd.Handle(prefix+"/debug/fgprof", p.midSecure(fgprof.Handler().ServeHTTP))
	}

	if p.cfg.EnableWebPrettyTrace {
		p.httpd.Handle(prefix+"/debug/prettytrace", p.midSecure(p.prettytrace))
	}

	if p.cfg.EnableGoPs {
		if err := validateGoPsAddr(p.cfg.GoPsAddr, p.cfg.AllowRemote); err != nil {
			return err
		}
		if err := agent.Listen(agent.Options{Addr: p.cfg.GoPsAddr}); err != nil {
			return errs.Wrap(err, "init gops agent failed")
		}
	}

	return nil
}

func (p *profd) Run(ctx context.Context) error {
	<-ctx.Done()
	if p.cfg.EnableGoPs {
		agent.Close()
	}
	return ctx.Err()
}

func (p *profd) SetCfg(cfg Cfg) {
	p.cfg = cfg
}

func (p *profd) Cfg() Cfg {
	return p.cfg
}

func (p *profd) midSecure(f http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !p.secure(w, r) {
			return
		}

		rc := http.NewResponseController(w)
		_ = rc.SetWriteDeadline(time.Time{})
		_ = rc.SetReadDeadline(time.Time{})

		f(w, r)
	}
}

func (p *profd) secure(w http.ResponseWriter, r *http.Request) bool {
	if !p.ipAllowed(w, r) {
		return false
	}

	if !p.auth(w, r) {
		return false
	}

	return true
}

func (p *profd) ipAllowed(w http.ResponseWriter, r *http.Request) bool {
	if p.cfg.AllowRemote {
		return true
	}

	peer, ok := peerAddr(r)
	if ok && peer.IsLoopback() {
		return true
	}

	http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
	return false
}

func peerAddr(r *http.Request) (netip.Addr, bool) {
	if ap, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
		return ap.Addr().WithZone("").Unmap(), true
	}
	if addr, err := netip.ParseAddr(r.RemoteAddr); err == nil {
		return addr.WithZone("").Unmap(), true
	}
	return netip.Addr{}, false
}

func normalizePrefix(prefix string) string {
	prefix = strings.TrimSpace(prefix)
	prefix = strings.Trim(prefix, "/")
	if prefix == "" {
		return ""
	}
	return "/" + prefix
}

func validateGoPsAddr(addr string, allowRemote bool) error {
	if addr == "" || allowRemote {
		return nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return errs.Wrapf(err, "invalid gops addr: %s", addr)
	}
	if host == "" {
		return errs.Errorf("gops addr listens on all interfaces while allowRemote is false: %s", addr)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.WithZone("").Unmap().IsLoopback() {
		return errs.Errorf("gops addr is not loopback while allowRemote is false: %s", addr)
	}
	return nil
}

func (p *profd) auth(w http.ResponseWriter, r *http.Request) bool {
	if p.cfg.WebAuthUser == "" && p.cfg.WebAuthPwd == "" {
		return true
	}
	user, pass, ok := r.BasicAuth()
	if ok && subtle.ConstantTimeCompare([]byte(user), []byte(p.cfg.WebAuthUser)) == 1 && subtle.ConstantTimeCompare([]byte(pass), []byte(p.cfg.WebAuthPwd)) == 1 {
		return true
	}

	w.Header().Set("WWW-Authenticate", `Basic realm="Restricted", charset="UTF-8"`)
	http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
	return false
}

func (p *profd) prettytrace(w http.ResponseWriter, r *http.Request) {
	p.prettystackMu.Lock()
	defer p.prettystackMu.Unlock()

	// Throttle requests.
	if time.Since(p.prettystackLastTime) < time.Second {
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return
	}

	webstack.SnapshotHandler(w, r)
	p.prettystackLastTime = time.Now()
}
