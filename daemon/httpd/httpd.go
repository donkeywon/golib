package httpd

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"

	"github.com/donkeywon/golib/boot"
	"github.com/donkeywon/golib/errs"
	"github.com/rs/zerolog"
)

const DaemonTypeHTTPd boot.DaemonType = "httpd"

var _ HTTPd = (*httpd)(nil)

const alreadyInitializedMsg = "httpd already started, register in OnCreated or Init"

// HTTPd is the HTTP server daemon.
type HTTPd interface {
	boot.Daemon
	SetRouter(Router)
	Use(...func(http.Handler) http.Handler)
	Handle(string, http.Handler)
	HandleFunc(string, func(http.ResponseWriter, *http.Request))
	Logger() *zerolog.Logger
}

type Router interface {
	http.Handler
	Handle(string, http.Handler)
	HandleFunc(string, func(http.ResponseWriter, *http.Request))
}

type httpd struct {
	cfg Cfg
	s   *http.Server

	l           *zerolog.Logger
	r           Router
	patterns    []string
	handlers    []http.Handler
	middlewares []func(http.Handler) http.Handler

	mu          sync.Mutex
	initialized bool
}

func New() boot.Daemon {
	return &httpd{}
}

func (h *httpd) Init(ctx context.Context) error {
	h.l = zerolog.Ctx(ctx)
	return nil
}

func (h *httpd) init() (err error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.initialized {
		return nil
	}
	defer func() {
		p := recover()
		if p != nil {
			err = errs.PanicToErrWithMsg(p, "init httpd router failed")
		}
	}()

	if h.s == nil {
		h.s = h.cfg.buildHTTPServer()
	}
	if h.r == nil {
		h.r = http.NewServeMux()
	}
	for i := range h.patterns {
		h.r.Handle(h.patterns[i], h.handlers[i])
	}
	h.s.Handler = h.buildHandlerChain(h.r)
	h.initialized = true
	return nil
}

func (h *httpd) Run(ctx context.Context) error {
	err := h.init()
	if err != nil {
		return err
	}

	errCh := make(chan error, 1)

	go func() {
		err := h.s.ListenAndServe()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err, ok := <-errCh:
		if !ok {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownCtx := context.WithoutCancel(ctx)
		if h.cfg.ShutdownTimeout > 0 {
			var cancel context.CancelFunc
			shutdownCtx, cancel = context.WithTimeout(shutdownCtx, h.cfg.ShutdownTimeout)
			defer cancel()
		}
		shutdownErr := h.s.Shutdown(shutdownCtx)
		serveErr := <-errCh
		return errors.Join(ctx.Err(), shutdownErr, serveErr)
	}
}

func (h *httpd) Use(mf ...func(http.Handler) http.Handler) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.initialized {
		panic(alreadyInitializedMsg)
	}
	for _, m := range mf {
		if m != nil {
			h.middlewares = append(h.middlewares, m)
		}
	}
}

func (h *httpd) Handle(pattern string, handler http.Handler) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.initialized {
		panic(alreadyInitializedMsg)
	}
	if handler == nil {
		panic("httpd: nil handler")
	}
	h.patterns = append(h.patterns, pattern)
	h.handlers = append(h.handlers, handler)
}

func (h *httpd) HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.initialized {
		panic(alreadyInitializedMsg)
	}
	if handler == nil {
		panic("httpd: nil handler")
	}
	h.patterns = append(h.patterns, pattern)
	h.handlers = append(h.handlers, http.HandlerFunc(handler))
}

func (h *httpd) SetCfg(cfg Cfg) {
	h.cfg = cfg
	h.s = h.cfg.buildHTTPServer()
}

func (h *httpd) SetRouter(r Router) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.initialized {
		panic(alreadyInitializedMsg)
	}
	if r == nil {
		panic("httpd: nil router")
	}
	h.r = r
}

func (h *httpd) Logger() *zerolog.Logger {
	return h.l
}

func (h *httpd) buildHandlerChain(next http.Handler) http.Handler {
	handler := next
	for _, m := range slices.Backward(h.middlewares) {
		handler = m(handler)
	}
	return handler
}
