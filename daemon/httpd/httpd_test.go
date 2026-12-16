package httpd

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func newTestHTTPd(t *testing.T) *httpd {
	t.Helper()
	h := &httpd{cfg: NewCfg()}
	require.NoError(t, h.Init(t.Context()))
	return h
}

func TestInit(t *testing.T) {
	h := newTestHTTPd(t)
	require.NotNil(t, h.l)
	require.False(t, h.initialized)
}

func TestInitIsIdempotent(t *testing.T) {
	h := newTestHTTPd(t)
	h.HandleFunc("GET /ping", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })

	require.NoError(t, h.init())
	srv := h.s

	require.True(t, h.initialized)
	require.NoError(t, h.init(), "second init must be a no-op")
	require.Same(t, srv, h.s)
}

// 注册必须在 Run 之前完成, 否则 panic; 消息里要指明正确的注册时机。
func TestRegisterAfterInitPanics(t *testing.T) {
	tests := []struct {
		name string
		reg  func(h *httpd)
	}{
		{name: "Use", reg: func(h *httpd) { h.Use(func(n http.Handler) http.Handler { return n }) }},
		{name: "Handle", reg: func(h *httpd) { h.Handle("GET /x", http.NotFoundHandler()) }},
		{name: "HandleFunc", reg: func(h *httpd) {
			h.HandleFunc("GET /x", func(http.ResponseWriter, *http.Request) {})
		}},
		{name: "SetRouter", reg: func(h *httpd) { h.SetRouter(http.NewServeMux()) }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newTestHTTPd(t)
			require.NoError(t, h.init())

			require.PanicsWithValue(t, alreadyInitializedMsg, func() { tt.reg(h) })
		})
	}
}

func TestRegisterNilPanics(t *testing.T) {
	tests := []struct {
		name string
		reg  func(h *httpd)
		msg  string
	}{
		{name: "nil handler", reg: func(h *httpd) { h.Handle("GET /x", nil) }, msg: "httpd: nil handler"},
		{
			name: "nil handler func",
			reg:  func(h *httpd) { h.HandleFunc("GET /x", nil) },
			msg:  "httpd: nil handler",
		},
		{name: "nil router", reg: func(h *httpd) { h.SetRouter(nil) }, msg: "httpd: nil router"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newTestHTTPd(t)
			require.PanicsWithValue(t, tt.msg, func() { tt.reg(h) })
		})
	}
}

func TestUseSkipsNilMiddleware(t *testing.T) {
	h := newTestHTTPd(t)
	h.Use(nil, func(n http.Handler) http.Handler { return n }, nil)

	require.Len(t, h.middlewares, 1)
}

// 中间件包在整张 mux 上: 打进来的请求先过中间件, 再进路由。
func TestMiddlewareWrapsRouter(t *testing.T) {
	h := newTestHTTPd(t)
	h.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Middleware", "1")
			next.ServeHTTP(w, r)
		})
	})
	h.HandleFunc("GET /ping", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("pong"))
	})
	require.NoError(t, h.init())

	rec := httptest.NewRecorder()
	h.s.Handler.ServeHTTP(rec, httptest.NewRequest("GET", "/ping", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "1", rec.Header().Get("X-Middleware"))
	require.Equal(t, "pong", rec.Body.String())

	// 未命中的路由也要经过中间件
	rec = httptest.NewRecorder()
	h.s.Handler.ServeHTTP(rec, httptest.NewRequest("GET", "/nope", nil))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.Equal(t, "1", rec.Header().Get("X-Middleware"))
}

// ServeMux 对重复 pattern 会 panic, init 必须把它转成 error 而不是炸掉进程。
func TestInitConvertsRouterPanicToError(t *testing.T) {
	h := newTestHTTPd(t)
	h.HandleFunc("GET /dup", func(http.ResponseWriter, *http.Request) {})
	h.HandleFunc("GET /dup", func(http.ResponseWriter, *http.Request) {})

	err := h.init()
	require.Error(t, err)
	require.ErrorContains(t, err, "init httpd router failed")
	require.False(t, h.initialized)
}

func TestRunReturnsListenError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	h := &httpd{cfg: NewCfg()}
	h.cfg.Addr = addr
	require.NoError(t, h.Init(t.Context()))

	// 先用一个已占用的端口让 ListenAndServe 直接失败
	occupied, err := net.Listen("tcp", addr)
	require.NoError(t, err)
	defer func() { _ = occupied.Close() }()

	require.Error(t, h.Run(t.Context()))
}

func TestRunServesAndShutsDown(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	h := &httpd{cfg: NewCfg()}
	h.cfg.Addr = addr
	require.NoError(t, h.Init(t.Context()))
	h.HandleFunc("GET /ping", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("pong"))
	})

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- h.Run(ctx) }()

	require.Eventually(t, func() bool {
		resp, err := http.Get("http://" + addr + "/ping")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 3*time.Second, 10*time.Millisecond)

	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return after ctx cancel")
	}
}

func TestRunInitError(t *testing.T) {
	h := newTestHTTPd(t)
	h.HandleFunc("GET /dup", func(http.ResponseWriter, *http.Request) {})
	h.HandleFunc("GET /dup", func(http.ResponseWriter, *http.Request) {})

	err := h.Run(t.Context())
	require.Error(t, err)
	require.ErrorContains(t, err, "init httpd router failed")

	// Run 的错误不能被当成 ErrServerClosed 吞掉
	require.False(t, errors.Is(err, http.ErrServerClosed))
}

func TestLogger(t *testing.T) {
	h := newTestHTTPd(t)
	require.Same(t, h.l, h.Logger())
}
