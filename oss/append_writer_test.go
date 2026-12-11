package oss

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// fakeAppend is a minimal OSS / Azure append-blob endpoint that records the calls it sees.
// Zero values mean "happy path".
type fakeAppend struct {
	createStatus   int
	appendStatus   int
	nextPosition   string
	noNextPosition bool

	creates  atomic.Int32
	appends  atomic.Int32
	requests atomic.Int32

	mu        sync.Mutex
	positions []string // 每次 append 记录的 position/Appendpos 值
}

func newFakeAppend(t *testing.T) (*fakeAppend, string) {
	t.Helper()
	f := &fakeAppend{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv.URL + "/bucket/key"
}

func (f *fakeAppend) recordPosition(v string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.positions = append(f.positions, v)
}

func (f *fakeAppend) positionsSeen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.positions...)
}

func (f *fakeAppend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.requests.Add(1)
	q := r.URL.Query()

	switch {
	case r.Method == http.MethodPut && r.Header.Get("X-Ms-Blob-Type") == "AppendBlob":
		f.creates.Add(1)
		w.WriteHeader(orDefault(f.createStatus, http.StatusCreated))
	case q.Get("comp") == "appendblock":
		f.appends.Add(1)
		f.recordPosition(r.Header.Get("X-Ms-Blob-Condition-Appendpos"))
		w.WriteHeader(orDefault(f.appendStatus, http.StatusCreated))
	case q.Has("append"):
		f.appends.Add(1)
		f.recordPosition(q.Get("position"))
		code := orDefault(f.appendStatus, http.StatusOK)
		if code == http.StatusOK && !f.noNextPosition {
			w.Header().Set("X-Rgw-Next-Append-Position", orDefaultString(f.nextPosition, "5"))
		}
		w.WriteHeader(code)
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

func orDefaultString(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func newAppendWriter(url string, offset int64) *AppendWriter {
	return NewAppendWriter(context.Background(), Cfg{
		URL:     url,
		Offset:  offset,
		Retry:   1,
		Timeout: 5 * time.Second,
	})
}

func TestNewAppendWriter(t *testing.T) {
	tests := []struct {
		name      string
		blob      bool
		offset    int64
		wantBlob  bool
		wantOffst int64
	}{
		{name: "oss", wantOffst: 0},
		{name: "oss with offset", offset: 7, wantOffst: 7},
		{name: "blob", blob: true, wantBlob: true},
		{name: "blob with offset", blob: true, offset: 3, wantBlob: true, wantOffst: 3},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, url := newFakeAppend(t)
			if tt.blob {
				url += "/core.windows.net/container/blob"
			}

			w := NewAppendWriter(context.Background(), Cfg{URL: url, Offset: tt.offset})

			require.Equal(t, tt.wantBlob, w.isBlob)
			require.Equal(t, tt.wantOffst, w.Offset())
			require.Equal(t, 1, w.cfg.Retry)
			require.Equal(t, 60*time.Second, w.cfg.Timeout)
			// offset > 0 表示 blob 已经存在, 构造时就要跳过 CreateAppendBlob
			require.Equal(t, tt.offset > 0, w.blobCreated)
		})
	}
}

func TestAppendWriterWrite(t *testing.T) {
	tests := []struct {
		name         string
		blob         bool
		offset       int64
		payload      []byte
		writes       int
		prepare      func(t *testing.T, w *AppendWriter, f *fakeAppend)
		wantErr      bool
		wantOffset   int64
		wantCreates  int32
		wantAppends  int32
		wantPosition []string
	}{
		{
			name:         "oss",
			payload:      []byte("hello"),
			wantOffset:   5,
			wantAppends:  1,
			wantPosition: []string{"0"},
		},
		{
			name:         "oss with offset",
			offset:       10,
			payload:      []byte("hello"),
			wantOffset:   5, // server reports the absolute next position
			wantAppends:  1,
			wantPosition: []string{"10"},
		},
		{
			name:    "oss zero length",
			payload: nil,
		},
		{
			name:         "blob",
			blob:         true,
			payload:      []byte("hello"),
			wantOffset:   5,
			wantCreates:  1,
			wantAppends:  1,
			wantPosition: []string{"0"},
		},
		{
			// offset > 0 说明 blob 已存在, 不能再 create
			name:         "blob with offset skips create",
			blob:         true,
			offset:       5,
			payload:      []byte("hello"),
			wantOffset:   10,
			wantAppends:  1,
			wantPosition: []string{"5"},
		},
		{
			name:         "blob created once for several writes",
			blob:         true,
			payload:      []byte("ab"),
			writes:       2,
			wantOffset:   4,
			wantCreates:  1,
			wantAppends:  2,
			wantPosition: []string{"0", "2"},
		},
		{
			name:    "closed writer",
			payload: []byte("hello"),
			prepare: func(_ *testing.T, w *AppendWriter, _ *fakeAppend) { w.cancel() },
			wantErr: true,
		},
		{
			name:        "create append blob fails",
			blob:        true,
			payload:     []byte("hello"),
			prepare:     func(_ *testing.T, _ *AppendWriter, f *fakeAppend) { f.createStatus = http.StatusInternalServerError },
			wantErr:     true,
			wantCreates: 1,
		},
		{
			name:         "append fails",
			payload:      []byte("hello"),
			prepare:      func(_ *testing.T, _ *AppendWriter, f *fakeAppend) { f.appendStatus = http.StatusInternalServerError },
			wantErr:      true,
			wantAppends:  1,
			wantPosition: []string{"0"},
		},
		{
			name:         "next position missing",
			payload:      []byte("hello"),
			prepare:      func(_ *testing.T, _ *AppendWriter, f *fakeAppend) { f.noNextPosition = true },
			wantErr:      true,
			wantAppends:  1,
			wantPosition: []string{"0"},
		},
		{
			name:         "next position not a number",
			payload:      []byte("hello"),
			prepare:      func(_ *testing.T, _ *AppendWriter, f *fakeAppend) { f.nextPosition = "abc" },
			wantErr:      true,
			wantAppends:  1,
			wantPosition: []string{"0"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, url := newFakeAppend(t)
			if tt.blob {
				url += "/core.windows.net/container/blob"
			}
			w := newAppendWriter(url, tt.offset)
			if tt.prepare != nil {
				tt.prepare(t, w, f)
			}

			writes := tt.writes
			if writes == 0 {
				writes = 1
			}
			for range writes {
				n, err := w.Write(tt.payload)
				require.Equal(t, tt.wantErr, err != nil, "err: %v", err)
				if !tt.wantErr {
					require.Equal(t, len(tt.payload), n)
				}
			}

			if tt.wantOffset != 0 {
				require.Equal(t, tt.wantOffset, w.Offset())
			}
			require.Equal(t, tt.wantCreates, f.creates.Load())
			require.Equal(t, tt.wantAppends, f.appends.Load())
			require.Equal(t, tt.wantPosition, f.positionsSeen(), "append 的 position/Appendpos 必须与写入偏移一致")
		})
	}
}

func TestAppendWriterClose(t *testing.T) {
	f, url := newFakeAppend(t)
	w := newAppendWriter(url, 0)

	_, err := w.Write([]byte("hello"))
	require.NoError(t, err)

	require.NoError(t, w.Close())
	require.ErrorIs(t, w.ctx.Err(), context.Canceled)

	_, err = w.Write([]byte("hello"))
	require.Error(t, err, "write after close must fail")
	require.EqualValues(t, 1, f.appends.Load())
}
