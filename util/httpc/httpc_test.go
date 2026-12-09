package httpc

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 本文件全部使用 table-driven 形式: 每个被测函数一张表, 覆盖其全部分支。

var errBoom = errors.New("boom")

// newResp 直接构造响应, 便于给 option 注入任意 body / 错误的 reader。
func newResp(status int, body string) *http.Response {
	return &http.Response{
		StatusCode:    status,
		Header:        http.Header{},
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
	}
}

func mustReq(t *testing.T) *http.Request {
	t.Helper()
	r, err := http.NewRequest(http.MethodPost, "http://example.com", nil)
	require.NoError(t, err)
	return r
}

func readAll(t *testing.T, r io.Reader) string {
	t.Helper()
	bs, err := io.ReadAll(r)
	require.NoError(t, err)
	return string(bs)
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

type errWriter struct{ err error }

func (w errWriter) Write([]byte) (int, error) { return 0, w.err }

// 四种长度提示接口, 覆盖 guessContentLength 的分支
type lenReader struct{ data []byte }

func (r *lenReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}
func (r *lenReader) Len() int { return len(r.data) }

type lenReader2 struct{ data []byte }

func (r *lenReader2) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}
func (r *lenReader2) Len() int64 { return int64(len(r.data)) }

type sizeReader struct{ data []byte }

func (r *sizeReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}
func (r *sizeReader) Size() int { return len(r.data) }

type sizeReader2 struct{ data []byte }

func (r *sizeReader2) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}
func (r *sizeReader2) Size() int64 { return int64(len(r.data)) }

// plainReader 没有任何长度提示
type plainReader struct{ data string }

func (r *plainReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// ============================================================================
// StatusCodeError
// ============================================================================

func TestStatusCodeError(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		code int
		want string
	}{
		{404, "unexpected response status code: 404"},
		{500, "unexpected response status code: 500"},
	} {
		assert.Equal(t, tc.want, StatusCodeError(tc.code).Error())
	}
}

// ============================================================================
// newDefaultClient / defaultClient
// ============================================================================

func TestNewDefaultClient(t *testing.T) {
	// 第二个子用例会替换全局 http.DefaultTransport, 不能 t.Parallel
	t.Run("clone default transport", func(t *testing.T) {
		c := newDefaultClient()
		tr, ok := c.Transport.(*http.Transport)
		require.True(t, ok)

		assert.Equal(t, 256, tr.MaxIdleConns)
		assert.Equal(t, 64, tr.MaxIdleConnsPerHost)
		assert.Equal(t, 128, tr.MaxConnsPerHost)
		assert.Equal(t, 15*time.Second, tr.ResponseHeaderTimeout)
		// Clone 必须保住默认 transport 的关键设置
		assert.NotNil(t, tr.Proxy)
		assert.NotNil(t, tr.DialContext)
		assert.True(t, tr.ForceAttemptHTTP2)
	})

	t.Run("fallback when default transport replaced", func(t *testing.T) {
		old := http.DefaultTransport
		http.DefaultTransport = roundTripperFunc(func(*http.Request) (*http.Response, error) { return nil, errBoom })
		defer func() { http.DefaultTransport = old }()

		assert.Same(t, http.DefaultClient, newDefaultClient())
	})

	t.Run("package default client is configured", func(t *testing.T) {
		tr, ok := defaultClient.Transport.(*http.Transport)
		require.True(t, ok)
		assert.Equal(t, 64, tr.MaxIdleConnsPerHost)
	})
}

// ============================================================================
// DoWithClientTimeout 及封装
// ============================================================================

func TestDoWithClientTimeout(t *testing.T) {
	t.Parallel()

	svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			time.Sleep(300 * time.Millisecond)
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer svr.Close()

	var got string
	tests := []struct {
		name      string
		ctx       context.Context
		timeout   time.Duration
		method    string
		url       string
		opts      []Option
		wantErr   string
		wantPanic any
	}{
		{name: "ok", ctx: context.Background(), method: http.MethodGet, opts: []Option{ToString(&got)}},
		{name: "with timeout", ctx: context.Background(), timeout: 5 * time.Second, method: http.MethodGet},
		{name: "nil option skipped", ctx: context.Background(), method: http.MethodGet, opts: []Option{nil, nil}},
		{name: "nil context", method: http.MethodGet, wantPanic: "nil context"},
		{
			name: "bad url", ctx: context.Background(), method: http.MethodGet,
			url: "://invalid", wantErr: "create http request failed",
		},
		{
			name: "deadline exceeded", ctx: context.Background(), timeout: 20 * time.Millisecond,
			method: http.MethodGet, url: svr.URL + "/slow", wantErr: "http request failed",
		},
		{
			name: "req option error", ctx: context.Background(), method: http.MethodGet,
			opts:    []Option{ReqOptionFunc(func(*http.Request) error { return errBoom })},
			wantErr: "handle http request failed",
		},
		{
			name: "resp option error", ctx: context.Background(), method: http.MethodGet,
			opts:    []Option{RespOptionFunc(func(*http.Response) error { return errBoom })},
			wantErr: "handle http response failed",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			u := tc.url
			if u == "" {
				u = svr.URL
			}
			call := func() error {
				return DoWithClientTimeout(tc.ctx, tc.timeout, tc.method, u, svr.Client(), tc.opts...)
			}
			if tc.wantPanic != nil {
				assert.PanicsWithValue(t, tc.wantPanic, func() { _ = call() })
				return
			}

			err := call()
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

// 三个封装: Do / DoTimeout / DoWithClient, 成功与错误透传
func TestDoWrappers(t *testing.T) {
	t.Parallel()

	svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer svr.Close()

	tests := []struct {
		name    string
		call    func(u string) error
		wantErr bool
	}{
		{"Do", func(u string) error { return Do(context.Background(), http.MethodGet, u) }, false},
		{"Do error", func(u string) error { return Do(context.Background(), http.MethodGet, u) }, true},
		{"DoTimeout zero", func(u string) error { return DoTimeout(context.Background(), 0, http.MethodGet, u) }, false},
		{"DoTimeout positive", func(u string) error {
			return DoTimeout(context.Background(), 5*time.Second, http.MethodGet, u)
		}, false},
		{"DoTimeout error", func(u string) error {
			return DoTimeout(context.Background(), 5*time.Second, http.MethodGet, u)
		}, true},
		{"DoWithClient", func(u string) error {
			return DoWithClient(context.Background(), http.MethodGet, u, svr.Client())
		}, false},
		{"DoWithClient error", func(u string) error {
			return DoWithClient(context.Background(), http.MethodGet, u, svr.Client())
		}, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			u := svr.URL
			if tc.wantErr {
				u = "://invalid"
			}
			err := tc.call(u)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

// 18 个方法封装: 方法名、header、body 都要透传到位
func TestMethodHelpers(t *testing.T) {
	t.Parallel()

	body := []byte("payload")
	dur := 5 * time.Second

	tests := []struct {
		name   string
		method string
		withB  bool
		call   func(ctx context.Context, u string, opts ...Option) error
	}{
		{"Get", http.MethodGet, false, Get},
		{"GetTimeout", http.MethodGet, false, func(ctx context.Context, u string, o ...Option) error {
			return GetTimeout(ctx, dur, u, o...)
		}},
		{"Post", http.MethodPost, true, Post},
		{"PostTimeout", http.MethodPost, true, func(ctx context.Context, u string, o ...Option) error {
			return PostTimeout(ctx, dur, u, o...)
		}},
		{"Head", http.MethodHead, false, Head},
		{"HeadTimeout", http.MethodHead, false, func(ctx context.Context, u string, o ...Option) error {
			return HeadTimeout(ctx, dur, u, o...)
		}},
		{"Delete", http.MethodDelete, false, Delete},
		{"DeleteTimeout", http.MethodDelete, false, func(ctx context.Context, u string, o ...Option) error {
			return DeleteTimeout(ctx, dur, u, o...)
		}},
		{"Put", http.MethodPut, true, Put},
		{"PutTimeout", http.MethodPut, true, func(ctx context.Context, u string, o ...Option) error {
			return PutTimeout(ctx, dur, u, o...)
		}},
		{"Patch", http.MethodPatch, true, Patch},
		{"PatchTimeout", http.MethodPatch, true, func(ctx context.Context, u string, o ...Option) error {
			return PatchTimeout(ctx, dur, u, o...)
		}},
		{"Connect", http.MethodConnect, true, Connect},
		{"ConnectTimeout", http.MethodConnect, true, func(ctx context.Context, u string, o ...Option) error {
			return ConnectTimeout(ctx, dur, u, o...)
		}},
		{"Options", http.MethodOptions, false, Options},
		{"OptionsTimeout", http.MethodOptions, false, func(ctx context.Context, u string, o ...Option) error {
			return OptionsTimeout(ctx, dur, u, o...)
		}},
		{"Trace", http.MethodTrace, false, Trace},
		{"TraceTimeout", http.MethodTrace, false, func(ctx context.Context, u string, o ...Option) error {
			return TraceTimeout(ctx, dur, u, o...)
		}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, tc.method, r.Method)
				assert.Equal(t, "yes", r.Header.Get("X-Test"))

				b, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				if tc.withB {
					assert.Equal(t, body, b)
				} else {
					assert.Empty(t, b)
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer svr.Close()

			opts := []Option{WithHeaders("X-Test", "yes")}
			if tc.withB {
				opts = append(opts, WithBody(body))
			}
			require.NoError(t, tc.call(context.Background(), svr.URL, opts...))
		})
	}
}

// ============================================================================
// Option 接口包装
// ============================================================================

func TestOptionFuncs(t *testing.T) {
	t.Parallel()

	t.Run("ReqOptionFunc", func(t *testing.T) {
		tests := []struct {
			name    string
			fn      func(*http.Request) error
			wantErr bool
		}{
			{"nil error", func(*http.Request) error { return nil }, false},
			{"error", func(*http.Request) error { return errBoom }, true},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				f := ReqOptionFunc(tc.fn)
				require.NoError(t, f.HandleResp(nil), "HandleResp is always nil")

				err := f.HandleReq(mustReq(t))
				if tc.wantErr {
					require.ErrorIs(t, err, errBoom)
					return
				}
				require.NoError(t, err)
			})
		}
	})

	t.Run("RespOptionFunc", func(t *testing.T) {
		tests := []struct {
			name    string
			fn      func(*http.Response) error
			wantErr bool
		}{
			{"nil error", func(*http.Response) error { return nil }, false},
			{"error", func(*http.Response) error { return errBoom }, true},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				f := RespOptionFunc(tc.fn)
				require.NoError(t, f.HandleReq(nil), "HandleReq is always nil")

				err := f.HandleResp(newResp(http.StatusOK, "ok"))
				if tc.wantErr {
					require.ErrorIs(t, err, errBoom)
					return
				}
				require.NoError(t, err)
			})
		}
	})
}

// ============================================================================
// WithHeaders / WithHeader / WithHeaderMap
// ============================================================================

func TestWithHeaders(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		kvs  []string
	}{
		{"empty", nil},
		{"one pair", []string{"X-A", "1"}},
		{"two pairs", []string{"X-A", "1", "X-B", "2"}},
		{"repeated key", []string{"X-A", "1", "X-A", "2"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := mustReq(t)
			require.NoError(t, WithHeaders(tc.kvs...).HandleReq(r))

			for i := 1; i < len(tc.kvs); i += 2 {
				assert.Contains(t, r.Header.Values(tc.kvs[i-1]), tc.kvs[i])
			}
		})
	}

	t.Run("odd kvs panics", func(t *testing.T) {
		assert.Panics(t, func() { WithHeaders("X-A", "1", "X-B") })
	})
}

func TestWithHeader(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		header http.Header
		want   map[string][]string
	}{
		{"nil", nil, map[string][]string{}},
		{"single", http.Header{"X-A": {"1"}}, map[string][]string{"X-A": {"1"}}},
		{"multi value", http.Header{"X-A": {"1", "2"}}, map[string][]string{"X-A": {"1", "2"}}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := mustReq(t)
			require.NoError(t, WithHeader(tc.header).HandleReq(r))
			for k, vs := range tc.want {
				assert.Equal(t, vs, r.Header.Values(k))
			}
		})
	}
}

func TestWithHeaderMap(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		m    map[string]string
		want map[string]string
	}{
		{"nil", nil, map[string]string{}},
		{"single", map[string]string{"X-A": "1"}, map[string]string{"X-A": "1"}},
		{"multi", map[string]string{"X-A": "1", "X-B": "2"}, map[string]string{"X-A": "1", "X-B": "2"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := mustReq(t)
			require.NoError(t, WithHeaderMap(tc.m).HandleReq(r))
			for k, v := range tc.want {
				assert.Equal(t, v, r.Header.Get(k))
			}
		})
	}
}

// ============================================================================
// body option
// ============================================================================

func TestWithBody(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		body []byte
	}{
		{"content", []byte("abc")},
		{"empty", nil},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := mustReq(t)
			require.NoError(t, WithBody(tc.body).HandleReq(r))

			assert.Equal(t, int64(len(tc.body)), r.ContentLength)
			assert.Equal(t, string(tc.body), readAll(t, r.Body))

			// GetBody 支持 307/308 重放与空闲连接重试
			rc, err := r.GetBody()
			require.NoError(t, err)
			assert.Equal(t, string(tc.body), readAll(t, rc))
		})
	}
}

func TestWithBody_RedirectReplay(t *testing.T) {
	t.Parallel()

	var replayed atomic.Bool
	svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/target" {
			b, _ := io.ReadAll(r.Body)
			replayed.Store(true)
			assert.Equal(t, "payload", string(b))
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Location", "/target")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer svr.Close()

	require.NoError(t, Post(context.Background(), svr.URL, WithBody([]byte("payload"))))
	assert.True(t, replayed.Load(), "307 应被跟随, 请求体需要能重放")
}

func TestWithBodyReader(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		reader   io.Reader
		wantLen  int64
		wantBody string
	}{
		{"read closer", io.NopCloser(strings.NewReader("rc")), 0, "rc"},
		{"has len", &lenReader{data: []byte("12345")}, 5, "12345"},
		{"has len2", &lenReader2{data: []byte("123456")}, 6, "123456"},
		{"has size", &sizeReader{data: []byte("1234")}, 4, "1234"},
		{"has size2", &sizeReader2{data: []byte("12345")}, 5, "12345"},
		{"no length hint", &plainReader{data: "plain"}, 0, "plain"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := mustReq(t)
			require.NoError(t, WithBodyReader(tc.reader).HandleReq(r))

			assert.Equal(t, tc.wantLen, r.ContentLength)
			assert.Nil(t, r.GetBody, "一次性 reader 无法重放")
			assert.Equal(t, tc.wantBody, readAll(t, r.Body))
		})
	}
}

func TestWithBodyMarshal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		value       any
		contentType string
		marshal     func(any) ([]byte, error)
		wantErr     bool
		wantBody    string
		wantCT      string
	}{
		{
			name: "ok", value: "custom", contentType: "text/plain",
			marshal:  func(v any) ([]byte, error) { return []byte(v.(string)), nil },
			wantBody: "custom", wantCT: "text/plain",
		},
		{
			name: "zero length", value: "", contentType: "text/plain",
			marshal:  func(any) ([]byte, error) { return nil, nil },
			wantBody: "", wantCT: "text/plain",
		},
		{
			name: "marshal error", value: "x", contentType: "text/plain",
			marshal: func(any) ([]byte, error) { return nil, errBoom },
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := mustReq(t)
			err := WithBodyMarshal(tc.value, tc.contentType, tc.marshal).HandleReq(r)
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "marshal request body failed")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantCT, r.Header.Get("Content-Type"))
			assert.Equal(t, int64(len(tc.wantBody)), r.ContentLength)
			assert.Equal(t, tc.wantBody, readAll(t, r.Body))

			rc, gerr := r.GetBody()
			require.NoError(t, gerr)
			assert.Equal(t, tc.wantBody, readAll(t, rc))
		})
	}
}

func TestWithBodyJSON(t *testing.T) {
	t.Parallel()

	type payload struct {
		A string `json:"a"`
	}

	r := mustReq(t)
	require.NoError(t, WithBodyJSON(payload{A: "b"}).HandleReq(r))
	assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
	assert.JSONEq(t, `{"a":"b"}`, readAll(t, r.Body))
	assert.NotNil(t, r.GetBody)
}

func TestWithBodyForm(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		form     url.Values
		wantBody string
	}{
		{"nil values", nil, ""},
		{"empty values", url.Values{}, ""},
		{"single", url.Values{"key": {"val"}}, "key=val"},
		{"multi", url.Values{"b": {"2", "3"}, "a": {"1"}}, "a=1&b=2&b=3"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := mustReq(t)
			require.NoError(t, WithBodyForm(tc.form).HandleReq(r))
			assert.Equal(t, "application/x-www-form-urlencoded", r.Header.Get("Content-Type"))
			assert.Equal(t, int64(len(tc.wantBody)), r.ContentLength)
			assert.Equal(t, tc.wantBody, readAll(t, r.Body))
		})
	}

	t.Run("nil request", func(t *testing.T) {
		require.NoError(t, WithBodyForm(url.Values{"a": {"1"}}).HandleReq(nil))
	})
}

// ============================================================================
// CheckStatusCode / CheckStatusCodeRange
// ============================================================================

func TestCheckStatusCode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		status   int
		body     string
		noPtr    bool
		expected []int
		writer   func() io.Writer
		wantErr  bool
		wantDump string
		wantJoin bool
	}{
		{name: "match", status: http.StatusOK, expected: []int{http.StatusOK}},
		{name: "match among many", status: http.StatusNotFound, expected: []int{http.StatusOK, http.StatusNotFound}},
		{name: "no expected", status: http.StatusInternalServerError},
		{name: "nil status ptr", status: http.StatusTeapot, noPtr: true},
		{name: "mismatch without writer", status: http.StatusInternalServerError, expected: []int{http.StatusOK}, wantErr: true},
		{
			name: "mismatch dumps body", status: http.StatusInternalServerError, body: "server boom",
			expected: []int{http.StatusOK},
			writer:   func() io.Writer { return &bytes.Buffer{} }, wantErr: true, wantDump: "server boom",
		},
		{
			name: "dump write error is joined", status: http.StatusInternalServerError, body: "server boom",
			expected: []int{http.StatusOK},
			writer:   func() io.Writer { return errWriter{err: errBoom} }, wantErr: true, wantJoin: true,
		},
		{
			// io.Copy 返回 io.EOF 时被当作正常结束, 不与状态码错误合并
			name: "dump write eof is ignored", status: http.StatusInternalServerError, body: "server boom",
			expected: []int{http.StatusOK},
			writer:   func() io.Writer { return errWriter{err: io.EOF} }, wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var w io.Writer
			if tc.writer != nil {
				w = tc.writer()
			}
			var sc int
			var ptr *int
			if !tc.noPtr {
				ptr = &sc
			}

			err := CheckStatusCode(w, ptr, tc.expected...).HandleResp(newResp(tc.status, tc.body))
			if !tc.noPtr {
				assert.Equal(t, tc.status, sc)
			}

			if !tc.wantErr {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			var se StatusCodeError
			require.ErrorAs(t, err, &se)
			assert.Equal(t, tc.status, int(se))

			if tc.wantDump != "" {
				assert.Equal(t, tc.wantDump, w.(*bytes.Buffer).String())
			}
			if tc.wantJoin {
				assert.Contains(t, err.Error(), "read response body failed")
			} else {
				assert.NotContains(t, err.Error(), "read response body failed")
			}
		})
	}
}

func TestCheckStatusCodeRange(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		status   int
		body     string
		noPtr    bool
		min, max int
		writer   func() io.Writer
		wantErr  bool
		wantDump string
		wantJoin bool
	}{
		{name: "middle", status: 204, min: 200, max: 299},
		{name: "lower boundary", status: 200, min: 200, max: 299},
		{name: "upper boundary", status: 299, min: 200, max: 299},
		{name: "nil status ptr", status: 200, min: 200, max: 299, noPtr: true},
		{name: "below range", status: 199, min: 200, max: 299, wantErr: true},
		{
			name: "above range dumps body", status: 500, body: "server boom", min: 200, max: 299,
			writer:  func() io.Writer { return &bytes.Buffer{} },
			wantErr: true, wantDump: "server boom",
		},
		{
			name: "dump write error is joined", status: 500, body: "server boom", min: 200, max: 299,
			writer:  func() io.Writer { return errWriter{err: errBoom} },
			wantErr: true, wantJoin: true,
		},
		{
			name: "dump write eof is ignored", status: 500, body: "server boom", min: 200, max: 299,
			writer:  func() io.Writer { return errWriter{err: io.EOF} },
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var w io.Writer
			if tc.writer != nil {
				w = tc.writer()
			}
			var sc int
			var ptr *int
			if !tc.noPtr {
				ptr = &sc
			}

			err := CheckStatusCodeRange(w, ptr, tc.min, tc.max).HandleResp(newResp(tc.status, tc.body))
			if !tc.noPtr {
				assert.Equal(t, tc.status, sc)
			}

			if !tc.wantErr {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			var se StatusCodeError
			require.ErrorAs(t, err, &se)

			if tc.wantDump != "" {
				assert.Equal(t, tc.wantDump, w.(*bytes.Buffer).String())
			}
			if tc.wantJoin {
				assert.Contains(t, err.Error(), "read response body failed")
			} else {
				assert.NotContains(t, err.Error(), "read response body failed")
			}
		})
	}
}

// ============================================================================
// DetachBody
// ============================================================================

func TestDetachBody(t *testing.T) {
	t.Parallel()

	resp := newResp(http.StatusOK, "detached")
	var dst io.ReadCloser
	require.NoError(t, DetachBody(&dst).HandleResp(resp))

	require.NotNil(t, dst)
	assert.Equal(t, http.NoBody, resp.Body, "原 body 要置空, 避免被上层 defer 关掉")
	assert.Equal(t, "detached", readAll(t, dst))
	require.NoError(t, dst.Close())
}

func TestDetachBody_SurvivesAutoClose(t *testing.T) {
	t.Parallel()

	svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("detached"))
	}))
	defer svr.Close()

	// DoWithClientTimeout 返回前会关掉 resp.Body, DetachBody 是唯一留住 body 的办法
	var body io.ReadCloser
	require.NoError(t, DoWithClientTimeout(context.Background(), 0, http.MethodGet, svr.URL, svr.Client(), DetachBody(&body)))
	require.NotNil(t, body)
	assert.Equal(t, "detached", readAll(t, body))
	require.NoError(t, body.Close())
}

// ============================================================================
// GetHeader / GetContentLength
// ============================================================================

func TestGetHeader(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		header http.Header
		key    string
		want   string
	}{
		{"present", http.Header{"X-T": {"a"}}, "X-T", "a"},
		{"multi value returns first", http.Header{"X-T": {"a", "b"}}, "X-T", "a"},
		{"case insensitive", http.Header{"X-T": {"a"}}, "x-t", "a"},
		{"missing", http.Header{}, "X-T", ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := newResp(http.StatusOK, "")
			resp.Header = tc.header

			var got string
			require.NoError(t, GetHeader(tc.key, &got).HandleResp(resp))
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestGetContentLength(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		resp *http.Response
		want int64
	}{
		{"zero", newResp(http.StatusOK, ""), 0},
		{"positive", newResp(http.StatusOK, "12345"), 5},
		{"unknown", &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, ContentLength: -1}, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got int64
			require.NoError(t, GetContentLength(&got).HandleResp(tc.resp))
			assert.Equal(t, tc.want, got)
		})
	}
}

// ============================================================================
// ToString / ToBytes / ToJSON / ToAnyDecode / ToAnyUnmarshal / ToWriter
// ============================================================================

func TestToString(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		resp    *http.Response
		want    string
		wantErr bool
	}{
		{"content", newResp(http.StatusOK, "hello"), "hello", false},
		{"empty", newResp(http.StatusOK, ""), "", false},
		{"read error", &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(errReader{err: errBoom})}, "", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			err := ToString(&got).HandleResp(tc.resp)
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "read response body failed")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestToBytes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		resp    *http.Response
		bufLen  int
		useN    bool
		wantN   int
		wantBuf string
		wantErr bool
	}{
		{name: "exact buffer", resp: newResp(http.StatusOK, "abc"), bufLen: 3, useN: true, wantN: 3, wantBuf: "abc"},
		{name: "nil n", resp: newResp(http.StatusOK, "xyz"), bufLen: 3, useN: false, wantBuf: "xyz"},
		{name: "short body eof ignored", resp: newResp(http.StatusOK, "ab"), bufLen: 5, useN: true, wantN: 2, wantBuf: "ab"},
		{name: "larger buffer", resp: newResp(http.StatusOK, "ab"), bufLen: 8, useN: true, wantN: 2, wantBuf: "ab"},
		{name: "empty buffer", resp: newResp(http.StatusOK, "abc"), bufLen: 0, useN: true, wantN: 0, wantBuf: ""},
		{
			name:   "read error",
			resp:   &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(errReader{err: errBoom})},
			bufLen: 4, useN: true, wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			buf := make([]byte, tc.bufLen)
			var n int
			var err error
			if tc.useN {
				err = ToBytes(&n, buf).HandleResp(tc.resp)
			} else {
				err = ToBytes(nil, buf).HandleResp(tc.resp)
			}

			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "read response body failed")
				return
			}
			require.NoError(t, err)
			if tc.useN {
				assert.Equal(t, tc.wantN, n)
				assert.Equal(t, tc.wantBuf, string(buf[:n]))
				return
			}
			assert.Equal(t, tc.wantBuf, string(buf))
		})
	}
}

func TestToJSON(t *testing.T) {
	t.Parallel()

	type payload struct {
		ID int `json:"id"`
	}

	tests := []struct {
		name    string
		resp    *http.Response
		want    int
		wantErr bool
	}{
		{"ok", newResp(http.StatusOK, `{"id":42}`), 42, false},
		{"empty body", newResp(http.StatusOK, ""), 0, true},
		{"invalid json", newResp(http.StatusOK, "not json"), 0, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got payload
			err := ToJSON(&got).HandleResp(tc.resp)
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "decode response body failed")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.ID)
		})
	}
}

func TestToAnyDecode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		decode  func(io.Reader, any) error
		wantErr bool
	}{
		{"ok", func(io.Reader, any) error { return nil }, false},
		{"io.EOF ignored", func(io.Reader, any) error { return io.EOF }, false},
		{"wrapped io.EOF ignored", func(io.Reader, any) error { return errors.Join(errors.New("ctx"), io.EOF) }, false},
		{"decode error", func(io.Reader, any) error { return errBoom }, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got any
			err := ToAnyDecode(&got, tc.decode).HandleResp(newResp(http.StatusOK, "body"))
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "decode response body failed")
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestToAnyUnmarshal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		resp        *http.Response
		unmarshaler func([]byte, any) error
		wantErr     string
	}{
		{"ok", newResp(http.StatusOK, "payload"), func(bs []byte, v any) error {
			*v.(*string) = string(bs)
			return nil
		}, ""},
		{"unmarshal error", newResp(http.StatusOK, "not json"), func([]byte, any) error {
			return errBoom
		}, "unmarshal response body failed: not json"},
		{
			"read all error",
			&http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(errReader{err: errBoom})},
			func([]byte, any) error { return nil },
			"read response body failed",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			err := ToAnyUnmarshal(&got, tc.unmarshaler).HandleResp(tc.resp)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "payload", got)
		})
	}
}

func TestToWriter(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		resp    *http.Response
		writer  io.Writer
		useN    bool
		wantN   int64
		wantOut string
		wantErr bool
	}{
		{name: "with n", resp: newResp(http.StatusOK, "writer-data"), writer: &bytes.Buffer{}, useN: true, wantN: 11, wantOut: "writer-data"},
		{name: "nil n", resp: newResp(http.StatusOK, "ok"), writer: &bytes.Buffer{}, useN: false, wantOut: "ok"},
		{name: "write error with n", resp: newResp(http.StatusOK, "ok"), writer: errWriter{err: errBoom}, useN: true, wantErr: true},
		{name: "write error nil n", resp: newResp(http.StatusOK, "ok"), writer: errWriter{err: errBoom}, useN: false, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var n int64
			var err error
			if tc.useN {
				err = ToWriter(tc.writer, &n).HandleResp(tc.resp)
			} else {
				err = ToWriter(tc.writer, nil).HandleResp(tc.resp)
			}

			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "read response body to writer failed")
				return
			}
			require.NoError(t, err)
			if tc.useN {
				assert.Equal(t, tc.wantN, n)
			}
			assert.Equal(t, tc.wantOut, tc.writer.(*bytes.Buffer).String())
		})
	}
}

// ============================================================================
// guessContentLength
// ============================================================================

func TestGuessContentLength(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   any
		want int64
	}{
		{"hasLen", &lenReader{data: []byte("12345")}, 5},
		{"hasLen2", &lenReader2{data: []byte("123456")}, 6},
		{"hasSize", &sizeReader{data: []byte("1234")}, 4},
		{"hasSize2", &sizeReader2{data: []byte("12345")}, 5},
		{"no hint", &plainReader{data: "hello"}, 0},
		{"nil", nil, 0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, guessContentLength(tc.in))
		})
	}
}
