package oss

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/donkeywon/golib/util/httpc"
	"github.com/stretchr/testify/require"
)

// fakeS3 is a minimal S3 / Azure block-blob endpoint that records the calls it sees.
// Zero values mean "happy path".
type fakeS3 struct {
	initDelay time.Duration

	initStatus   int
	initBody     string
	partStatus   int
	noEtag       bool
	completeCode int
	completeBody string
	abortStatus  int

	// initReady 在服务端即将返回 UploadId 时关闭, 用于精确控制 Close 时机
	initReady chan struct{}
	initOnce  sync.Once

	mu          sync.Mutex
	partBodies  []string // 分片内容 (到达顺序)
	completeXML string

	inits     atomic.Int32
	aborts    atomic.Int32
	completes atomic.Int32
	parts     atomic.Int32
}

func newFakeS3(t *testing.T, initDelay time.Duration) (*fakeS3, string) {
	t.Helper()
	f := &fakeS3{initDelay: initDelay}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv.URL + "/bucket/key"
}

// newFakeBlobS3 returns the same endpoint addressed as an Azure URL, so IsAzblob matches.
func newFakeBlobS3(t *testing.T) (*fakeS3, string) {
	t.Helper()
	f, url := newFakeS3(t, 0)
	return f, url + "/core.windows.net/container/blob"
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodPost && q.Has("uploads"):
		f.inits.Add(1)
		time.Sleep(f.initDelay)
		if f.initReady != nil {
			f.initOnce.Do(func() { close(f.initReady) })
			// 等客户端取消(Close 打断在途 init)再决定是否返回 UploadId,
			// 否则响应可能在 Close 之前就写出去, "init 被打断" 这条路径会偶发不成立。
			<-r.Context().Done()
			return
		}
		code := orDefault(f.initStatus, http.StatusOK)
		w.WriteHeader(code)
		switch {
		case f.initBody != "":
			fmt.Fprint(w, f.initBody)
		case code == http.StatusOK:
			fmt.Fprint(w, "<InitiateMultipartUploadResult><UploadId>UP</UploadId></InitiateMultipartUploadResult>")
		}
	case q.Get("comp") == "block":
		f.parts.Add(1)
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.partBodies = append(f.partBodies, string(body))
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	case q.Get("comp") == "blocklist":
		f.completes.Add(1)
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.completeXML = string(body)
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	case r.Method == http.MethodPut && q.Has("partNumber"):
		f.parts.Add(1)
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.partBodies = append(f.partBodies, string(body))
		f.mu.Unlock()
		code := orDefault(f.partStatus, http.StatusOK)
		if code != http.StatusOK {
			w.WriteHeader(code)
			return
		}
		if !f.noEtag {
			w.Header().Set("ETag", `"etag"`)
		}
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodDelete && q.Has("uploadId"):
		f.aborts.Add(1)
		w.WriteHeader(orDefault(f.abortStatus, http.StatusNoContent))
	case r.Method == http.MethodPost && q.Has("uploadId"):
		f.completes.Add(1)
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.completeXML = string(body)
		f.mu.Unlock()
		code := orDefault(f.completeCode, http.StatusOK)
		w.WriteHeader(code)
		switch {
		case f.completeBody != "":
			fmt.Fprint(w, f.completeBody)
		case code == http.StatusOK:
			fmt.Fprint(w, "<CompleteMultipartUploadResult/>")
		}
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

func orDefault(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

func newTestWriter(url string, parallel int) *MultiPartWriter {
	return NewMultiPartWriter(context.Background(), Cfg{
		URL:      url,
		Retry:    1,
		Timeout:  5 * time.Second,
		Parallel: parallel,
	})
}

func TestMultiPartWriterComplete(t *testing.T) {
	tests := []struct {
		name     string
		blob     bool
		query    bool
		writes   int
		parallel int
	}{
		{name: "serial", parallel: 1, writes: 1},
		{name: "parallel", parallel: 3, writes: 1},
		{name: "serial two writes", parallel: 1, writes: 2},
		{name: "url with query", parallel: 1, writes: 1, query: true},
		{name: "parallel two writes", parallel: 3, writes: 2},
		{name: "blob serial", parallel: 1, writes: 1, blob: true},
		{name: "blob parallel", parallel: 3, writes: 1, blob: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, url := newFakeS3(t, 0)
			if tt.blob {
				url += "/core.windows.net/container/blob"
			}
			if tt.query {
				url += "?x=1"
			}

			w := newTestWriter(url, tt.parallel)
			for range tt.writes {
				n, err := w.Write([]byte("hello"))
				require.NoError(t, err)
				require.Equal(t, 5, n)
			}

			require.NoError(t, w.Close())
			require.EqualValues(t, 1, f.completes.Load())
			require.Zero(t, f.aborts.Load())
			require.EqualValues(t, tt.writes, f.parts.Load())
			if tt.blob {
				require.Empty(t, w.uploadID, "blob path must not create a multipart session")
			} else {
				require.Equal(t, "UP", w.uploadID)
			}
		})
	}
}

// TestMultiPartWriterWriteEdge covers the early exits of Write.
func TestMultiPartWriterWriteEdge(t *testing.T) {
	tests := []struct {
		name    string
		payload []byte
		prepare func(t *testing.T, w *MultiPartWriter)
		wantErr bool
		wantP   int
		aborted bool
	}{
		{
			name:    "zero length writes nothing",
			payload: nil,
		},
		{
			name:    "context cancelled",
			payload: []byte("x"),
			prepare: func(_ *testing.T, w *MultiPartWriter) { w.cancel() },
			wantErr: true,
		},
		{
			name:    "previous error is reported",
			payload: []byte("x"),
			prepare: func(_ *testing.T, w *MultiPartWriter) { w.uploadErrs.Add(errors.New("boom")) },
			wantErr: true,
		},
		{
			name:    "close channel closed",
			payload: []byte("x"),
			prepare: func(_ *testing.T, w *MultiPartWriter) { close(w.closeCh) },
			wantErr: true,
			aborted: true,
		},
		{
			name:    "close channel closed with empty payload",
			payload: nil,
			prepare: func(_ *testing.T, w *MultiPartWriter) { close(w.closeCh) },
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, url := newFakeS3(t, 0)
			w := NewMultiPartWriter(context.Background(), Cfg{URL: url, Retry: 1, Timeout: time.Second})
			if tt.prepare != nil {
				tt.prepare(t, w)
			}

			n, err := w.Write(tt.payload)
			require.Equal(t, tt.wantP, n)
			require.Equal(t, tt.wantErr, err != nil, "err: %v", err)
			require.Equal(t, tt.aborted, w.aborted)
		})
	}
}

// TestMultiPartWriterCloseDuringInit is the regression guard for the lazy-init
// race: Close must not race with init, and must never leave an upload session
// behind that it could have aborted.
func TestMultiPartWriterCloseDuringInit(t *testing.T) {
	tests := []struct {
		name     string
		parallel int
	}{
		{name: "serial", parallel: 1},
		{name: "parallel", parallel: 3},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, url := newFakeS3(t, 0)
			f.initReady = make(chan struct{})
			w := newTestWriter(url, tt.parallel)

			done := make(chan error, 1)
			go func() {
				_, err := w.Write([]byte("hello"))
				done <- err
			}()

			// 服务端即将返回 UploadId 的瞬间触发 Close: 取消会杀死在途的 init
			// 请求, 因此这里不会产生 upload session, abort 次数为 0 才是正确
			// 且无泄漏的结局; "init 成功后 Close 再 abort" 由 CloseStates 覆盖。
			<-f.initReady
			closeErr := w.Close()
			writeErr := <-done

			require.Error(t, writeErr, "Write must not report success when the writer closed under it")
			require.NoError(t, closeErr)
			require.Empty(t, w.uploadID)
			require.Zero(t, f.aborts.Load(), "init 未完成, 不得产生孤儿 session 的 abort")
			require.Zero(t, f.completes.Load())
		})
	}
}

func TestMultiPartWriterCloseWithoutWrite(t *testing.T) {
	f, url := newFakeS3(t, 0)
	w := newTestWriter(url, 1)

	require.NoError(t, w.Close())

	require.Zero(t, f.inits.Load(), "Close must not create an upload session")
	require.Zero(t, f.aborts.Load())
	require.Zero(t, f.completes.Load())
}

// TestMultiPartWriterCloseWithError covers the forced-close semantics.
func TestMultiPartWriterCloseWithError(t *testing.T) {
	t.Run("nil equals close", func(t *testing.T) {
		f, url := newFakeS3(t, 0)
		w := newTestWriter(url, 1)

		require.NoError(t, w.CloseWithError(nil))
		require.Zero(t, f.inits.Load())
		require.Zero(t, f.aborts.Load())
	})

	t.Run("force aborts an initialized session", func(t *testing.T) {
		f, url := newFakeS3(t, 0)
		w := newTestWriter(url, 1)

		require.NoError(t, w.initLocked())
		require.NotEmpty(t, w.uploadID)

		require.NoError(t, w.CloseWithError(io.ErrClosedPipe))
		require.EqualValues(t, 1, f.aborts.Load())
		require.Zero(t, f.completes.Load())
	})

	t.Run("abort error surfaces", func(t *testing.T) {
		f, url := newFakeS3(t, 0)
		f.abortStatus = http.StatusInternalServerError
		w := newTestWriter(url, 1)

		require.NoError(t, w.initLocked())

		err := w.CloseWithError(io.ErrClosedPipe)
		require.Error(t, err, "abort 失败的错误必须透出")
		require.EqualValues(t, 1, f.aborts.Load())
	})

	t.Run("upload error wins over forced", func(t *testing.T) {
		f, url := newFakeS3(t, 0)
		w := newTestWriter(url, 1)

		require.NoError(t, w.initLocked())
		w.uploadErrs.Add(errors.New("upload boom"))

		err := w.CloseWithError(io.ErrClosedPipe)
		require.EqualError(t, err, "upload boom")
		require.EqualValues(t, 1, f.aborts.Load())
	})
}

func TestMultiPartWriterWriteAfterClose(t *testing.T) {
	_, url := newFakeS3(t, 0)
	w := newTestWriter(url, 1)

	require.NoError(t, w.Close())

	_, err := w.Write([]byte("hello"))
	require.Error(t, err)
}

// TestMultiPartWriterCloseStates covers the three ways Close can decide to abort.
func TestMultiPartWriterCloseStates(t *testing.T) {
	tests := []struct {
		name        string
		closeDuring func(t *testing.T, w *MultiPartWriter)
		wantErr     error
		wantAborts  int32
	}{
		{
			name: "caller cancelled",
			closeDuring: func(t *testing.T, w *MultiPartWriter) {
				t.Helper()
				w.cancel()
			},
			wantAborts: 1,
		},
		{
			// TryLock fails, so Close must report errWriterClosed even though the
			// in-flight writer never touched w.aborted itself.
			name: "close interrupts in-flight writer",
			closeDuring: func(t *testing.T, w *MultiPartWriter) {
				t.Helper()
				w.writeMu.Lock()
				go func() {
					<-w.ctx.Done() // Close 已 TryLock 失败并 cancel, 正卡在 Lock 上
					w.writeMu.Unlock()
				}()
			},
			wantErr:    errWriterClosed,
			wantAborts: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, url := newFakeS3(t, 0)
			w := newTestWriter(url, 1)
			_, err := w.Write([]byte("hello"))
			require.NoError(t, err)

			tt.closeDuring(t, w)
			err = w.Close()

			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				require.Error(t, err)
			}
			require.Equal(t, tt.wantAborts, f.aborts.Load())
			require.Zero(t, f.completes.Load())
		})
	}
}

func TestMultiPartWriterAbortsOnFailure(t *testing.T) {
	tests := []struct {
		name        string
		parallel    int
		noEtag      bool
		abortStatus int
	}{
		{name: "serial status", parallel: 1},
		{name: "serial missing etag", parallel: 1, noEtag: true},
		{name: "parallel status", parallel: 3},
		{name: "parallel missing etag", parallel: 3, noEtag: true},
		{name: "serial abort also fails", parallel: 1, abortStatus: http.StatusInternalServerError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, url := newFakeS3(t, 0)
			if tt.noEtag {
				f.noEtag = true
			} else {
				f.partStatus = http.StatusInternalServerError
			}
			f.abortStatus = tt.abortStatus
			w := newTestWriter(url, tt.parallel)

			_, err := w.Write([]byte("hello"))
			if tt.parallel == 1 {
				require.Error(t, err, "serial write must surface the failure")
			} else {
				require.NoError(t, err, "parallel write is fire and forget")
			}

			err = w.Close()
			// The serial write already handed the error to the caller; Close only
			// reports it again when nobody consumed it (parallel) or when the abort
			// request itself failed.
			if tt.parallel > 1 || tt.abortStatus != 0 {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Positive(t, f.aborts.Load(), "failed upload must be aborted")
			require.Zero(t, f.completes.Load())
		})
	}
}

// TestMultiPartWriterInitFailures covers the three ways initMultiPart can fail.
func TestMultiPartWriterInitFailures(t *testing.T) {
	tests := []struct {
		name string
		body string
		code int
	}{
		{name: "init status", code: http.StatusInternalServerError},
		{name: "bad xml", body: "<InitiateMultipartUploadResult><UploadId>"},
		{name: "empty upload id", body: "<InitiateMultipartUploadResult></InitiateMultipartUploadResult>"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, url := newFakeS3(t, 0)
			f.initStatus = tt.code
			f.initBody = tt.body
			w := newTestWriter(url, 1)

			_, err := w.Write([]byte("hello"))
			require.Error(t, err)
			require.NoError(t, w.Close(), "failed init must not leave an error behind")
			require.Zero(t, f.aborts.Load())
			require.Zero(t, f.completes.Load())
		})
	}
}

func TestMultiPartWriterCompleteFailures(t *testing.T) {
	tests := []struct {
		name       string
		parallel   int
		code       int
		body       string
		abortCode  int
		wantAborts int32
	}{
		{
			name:       "complete rejected",
			code:       http.StatusInternalServerError,
			wantAborts: 1,
		},
		{
			name:       "complete returns error body",
			body:       "<Error><Code>InternalError</Code></Error>",
			wantAborts: 1,
		},
		{
			name:       "complete rejected and abort rejected",
			parallel:   3,
			code:       http.StatusInternalServerError,
			abortCode:  http.StatusInternalServerError,
			wantAborts: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, url := newFakeS3(t, 0)
			f.completeCode = tt.code
			f.completeBody = tt.body
			f.abortStatus = tt.abortCode
			w := newTestWriter(url, tt.parallel)

			_, err := w.Write([]byte("hello"))
			require.NoError(t, err)

			err = w.Close()
			require.Error(t, err)
			require.Equal(t, tt.wantAborts, f.aborts.Load())
		})
	}
}

// TestMultiPartWriterParallelWriteBlocked pins the two select branches of the
// parallel enqueue: the writer is blocked on a request channel nobody reads.
func TestMultiPartWriterParallelWriteBlocked(t *testing.T) {
	tests := []struct {
		name  string
		stop  func(w *MultiPartWriter)
		abort bool
	}{
		{
			name:  "context cancelled",
			stop:  func(w *MultiPartWriter) { w.cancel() },
			abort: false,
		},
		{
			name:  "close channel closed",
			stop:  func(w *MultiPartWriter) { close(w.closeCh) },
			abort: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, url := newFakeS3(t, 0)
			w := NewMultiPartWriter(context.Background(), Cfg{URL: url, Retry: 1, Timeout: time.Second, Parallel: 2})
			w.initialized = true
			w.parallelUploadPartReqCh = make(chan *uploadPartReq) // no receiver: send blocks

			done := make(chan error, 1)
			go func() {
				_, err := w.Write([]byte("hello"))
				done <- err
			}()

			time.Sleep(50 * time.Millisecond) // let Write block on the send
			tt.stop(w)

			require.Error(t, <-done)
			require.Equal(t, tt.abort, w.aborted)
		})
	}
}

func TestMultiPartWriterUploadWorkerBranches(t *testing.T) {
	tests := []struct {
		name     string
		prepare  func(w *MultiPartWriter)
		wantErrs bool
	}{
		{
			name:     "skips request after an error",
			prepare:  func(w *MultiPartWriter) { w.uploadErrs.Add(errors.New("boom")) },
			wantErrs: true,
		},
		{
			name:     "rejects request after cancel",
			prepare:  func(w *MultiPartWriter) { w.cancel() },
			wantErrs: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, url := newFakeS3(t, 0)
			w := NewMultiPartWriter(context.Background(), Cfg{URL: url, Retry: 1, Timeout: time.Second})
			w.bufCh = make(chan []byte, 4)
			w.parallelUploadPartReqCh = make(chan *uploadPartReq)
			w.parallelWg.Add(1)
			go w.uploadWorker(0)

			tt.prepare(w)
			w.parallelUploadPartReqCh <- &uploadPartReq{partNo: 1, b: []byte("x")}
			close(w.closeCh)
			w.parallelWg.Wait()

			require.Equal(t, tt.wantErrs, w.uploadErrs.Has())
		})
	}
}

func TestMultiPartWriterHandleParallelResult(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(w *MultiPartWriter)
		err     error
		wantErr bool
	}{
		{
			name:    "cancel noise is swallowed when an error is already recorded",
			prepare: func(w *MultiPartWriter) { w.uploadErrs.Add(errors.New("boom")) },
			err:     context.Canceled,
			wantErr: true,
		},
		{
			name:    "worker failure is recorded and cancels the writer",
			err:     errors.New("part failed"),
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, url := newFakeS3(t, 0)
			w := newTestWriter(url, 1)
			if tt.prepare != nil {
				tt.prepare(w)
			}

			w.handleParallelResult(uploadPartResult{err: tt.err}, 0)

			require.Equal(t, tt.wantErr, w.uploadErrs.Has())
			if tt.err == context.Canceled {
				require.Equal(t, "boom", w.uploadErrs.Load().Error(), "cancel noise must not replace the real error")
				return
			}
			require.ErrorIs(t, w.ctx.Err(), context.Canceled)
		})
	}
}

func TestMultiPartWriterHelperBranches(t *testing.T) {
	t.Run("recycle buffer drops when the pool is full", func(t *testing.T) {
		_, url := newFakeS3(t, 0)
		w := newTestWriter(url, 1)
		w.bufCh = make(chan []byte, 1)
		w.bufCh <- make([]byte, 1)

		w.recycleBuf([]byte("x"))
		require.Len(t, w.bufCh, 1)
	})

	t.Run("complete without parts and without upload id", func(t *testing.T) {
		_, url := newFakeBlobS3(t)
		w := newTestWriter(url, 1)
		require.NoError(t, w.complete())
	})

	t.Run("abort is a no-op for blob", func(t *testing.T) {
		_, url := newFakeBlobS3(t)
		w := newTestWriter(url, 1)
		require.NoError(t, w.abort())
	})

	t.Run("init sees a closed writer", func(t *testing.T) {
		_, url := newFakeBlobS3(t)
		w := newTestWriter(url, 1)
		close(w.closeCh)

		require.ErrorIs(t, w.initLocked(), errWriterClosed)
		require.True(t, w.aborted)
	})

	t.Run("init sees a cancelled context", func(t *testing.T) {
		_, url := newFakeBlobS3(t)
		w := newTestWriter(url, 1)
		w.cancel()

		require.ErrorIs(t, w.initLocked(), context.Canceled)
	})

	t.Run("retry upload part with a cancelled context", func(t *testing.T) {
		_, url := newFakeS3(t, 0)
		w := newTestWriter(url, 1)
		w.cancel()

		r := w.retryUploadPart(1, []byte("x"))
		require.ErrorIs(t, r.err, context.Canceled)
	})
}

func TestMultiPartWriterCloseIdempotent(t *testing.T) {
	_, url := newFakeS3(t, 0)
	w := newTestWriter(url, 1)

	_, err := w.Write([]byte("x"))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.NoError(t, w.Close())
}

// TestMultiPartWriterCloseWithCancelledCaller covers Close when the context
// handed to the constructor is already cancelled.
func TestMultiPartWriterCloseWithCancelledCaller(t *testing.T) {
	f, url := newFakeS3(t, 0)
	ctx, cancel := context.WithCancel(context.Background())
	w := NewMultiPartWriter(ctx, Cfg{URL: url, Retry: 1, Timeout: time.Second})

	_, err := w.Write([]byte("hello"))
	require.NoError(t, err)

	cancel()
	err = w.Close()
	require.ErrorIs(t, err, context.Canceled)
	require.EqualValues(t, 1, f.aborts.Load())
	require.Zero(t, f.completes.Load())
}

// TestMultiPartWriterWriteWithRecordedError covers the branches that prefer a
// previously recorded upload error over the context / close signal.
func TestMultiPartWriterWriteWithRecordedError(t *testing.T) {
	t.Run("context cancelled", func(t *testing.T) {
		_, url := newFakeS3(t, 0)
		w := newTestWriter(url, 1)
		w.uploadErrs.Add(errors.New("upload failed"))
		w.cancel()

		_, err := w.Write([]byte("hello"))
		require.EqualError(t, err, "upload failed")
	})

	t.Run("blocked parallel send", func(t *testing.T) {
		_, url := newFakeS3(t, 0)
		w := NewMultiPartWriter(context.Background(), Cfg{URL: url, Retry: 1, Timeout: time.Second, Parallel: 2})
		w.initialized = true
		w.parallelUploadPartReqCh = make(chan *uploadPartReq) // no receiver: send blocks

		done := make(chan error, 1)
		go func() {
			_, err := w.Write([]byte("hello"))
			done <- err
		}()

		time.Sleep(50 * time.Millisecond)
		w.uploadErrs.Add(errors.New("upload failed")) // recorded while the send is blocked
		w.cancel()
		require.EqualError(t, <-done, "upload failed")
	})
}

// TestMultiPartWriterReusesSmallBuffer covers the buffer pool branch where the
// recycled buffer is too small for the next write.
func TestMultiPartWriterReusesSmallBuffer(t *testing.T) {
	f, url := newFakeS3(t, 0)
	w := newTestWriter(url, 2)
	w.initialized = true
	w.curPartNo = 1 // 镜像 initLocked 的初始化
	w.bufCh = make(chan []byte, 2)
	w.bufCh <- make([]byte, 1)
	w.parallelUploadPartReqCh = make(chan *uploadPartReq, 1)

	n, err := w.Write([]byte("0123456789"))
	require.NoError(t, err)
	require.Equal(t, 10, n)

	// 取出上传请求, 验证池化缓冲扩容后内容与长度完整
	select {
	case req := <-w.parallelUploadPartReqCh:
		require.Equal(t, "0123456789", string(req.b))
		require.Equal(t, 1, req.partNo)
	default:
		t.Fatal("expected a part request on the parallel channel")
	}

	close(w.closeCh)
	require.Zero(t, f.completes.Load())
}

// TestMultiPartWriterPartOrderAndContent verifies the fake endpoint actually
// sees the uploaded bytes and the CompleteMultipartUpload XML in part order.
func TestMultiPartWriterPartOrderAndContent(t *testing.T) {
	f, url := newFakeS3(t, 0)
	w := newTestWriter(url, 3)

	for _, s := range []string{"aa", "bb", "cc"} {
		_, err := w.Write([]byte(s))
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())

	f.mu.Lock()
	bodies := slices.Clone(f.partBodies)
	xml := f.completeXML
	f.mu.Unlock()

	slices.Sort(bodies)
	require.Equal(t, []string{"aa", "bb", "cc"}, bodies, "分片内容必须完整送达")
	require.EqualValues(t, 1, f.completes.Load())

	// Complete 请求中的 PartNumber 必须按 1,2,3 顺序出现
	var idx []int
	for _, n := range []string{"1", "2", "3"} {
		idx = append(idx, strings.Index(xml, "<PartNumber>"+n+"</PartNumber>"))
	}
	require.NotContains(t, idx, -1, "complete XML 缺少 PartNumber: %s", xml)
	for i := 1; i < len(idx); i++ {
		require.Less(t, idx[i-1], idx[i], "complete XML 分片顺序错误: %s", xml)
	}
}

// TestMultiPartWriterCompleteAbortsEmptySession covers Close of an initialised
// writer that never received a part: the empty upload session must be aborted.
func TestMultiPartWriterCompleteAbortsEmptySession(t *testing.T) {
	f, url := newFakeS3(t, 0)
	w := newTestWriter(url, 1)

	require.NoError(t, w.initLocked())
	require.NotEmpty(t, w.uploadID)

	require.NoError(t, w.Close())
	require.EqualValues(t, 1, f.aborts.Load())
	require.Zero(t, f.completes.Load())
}

func TestAppendQuery(t *testing.T) {
	tests := []struct {
		name  string
		raw   string
		query string
		want  string
	}{
		{name: "no query", raw: "http://h/b/k", query: "uploads", want: "http://h/b/k?uploads"},
		{name: "with query", raw: "http://h/b/k?a=1", query: "uploads", want: "http://h/b/k?a=1&uploads"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, appendQuery(tt.raw, tt.query))
		})
	}
}

func TestRetryable(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "generic", err: errors.New("network"), want: true},
		{name: "server error", err: httpc.StatusCodeError(http.StatusInternalServerError), want: true},
		{name: "request timeout", err: httpc.StatusCodeError(http.StatusRequestTimeout), want: true},
		{name: "too many requests", err: httpc.StatusCodeError(http.StatusTooManyRequests), want: true},
		{name: "client error", err: httpc.StatusCodeError(http.StatusNotFound), want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, retryable(tt.err))
		})
	}
}
