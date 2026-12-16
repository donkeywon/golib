package oss

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/avast/retry-go/v4"
	"github.com/donkeywon/golib/errs"
	"github.com/donkeywon/golib/util/httpc"
	"github.com/donkeywon/golib/util/httpu"
	"github.com/donkeywon/golib/util/ossutil"
)

// MultiPartWriter uploads an object in parts (optionally in parallel) and completes or
// aborts the upload session on Close / CloseWithError.
// for S3-compatible object storage
// (AWS S3, Aliyun OSS, Huawei OBS, Azure Blob, MinIO) with built-in request signing.
// MUST use with [bufio.NewWriterSize].
type MultiPartWriter struct {
	ctx    context.Context
	cancel context.CancelFunc
	cfg    Cfg

	writeMu     sync.Mutex
	initialized bool
	closed      bool
	aborted     bool

	isBlob   bool
	uploadID string

	curPartNo int
	parts     []Part
	blockList []string

	parallelUploadPartReqCh chan *uploadPartReq
	bufCh                   chan []byte
	parallelResult          []uploadPartResult
	uploadErrs              errs.LoadOnceError
	parallelWg              sync.WaitGroup
	closeOnce               func() error
	forceAborted            atomic.Bool
	closeCh                 chan struct{}
	mu                      sync.Mutex
}

// NewMultiPartWriter creates a multipart writer for cfg.URL.
func NewMultiPartWriter(ctx context.Context, cfg Cfg) *MultiPartWriter {
	cfg.setDefaults()
	w := &MultiPartWriter{
		cfg:     cfg,
		isBlob:  ossutil.IsAzblob(cfg.URL),
		closeCh: make(chan struct{}),
	}
	w.ctx, w.cancel = context.WithCancel(ctx)

	w.closeOnce = sync.OnceValue(func() error {
		forced := w.forceAborted.Load()
		close(w.closeCh)

		interrupted := false
		if forced {
			w.cancel()
			w.writeMu.Lock()
		} else if !w.writeMu.TryLock() {
			interrupted = true
			w.cancel()
			w.writeMu.Lock()
		}
		w.closed = true
		aborted := w.aborted
		initialized := w.initialized
		w.writeMu.Unlock()

		if !initialized {
			w.cancel()
			return nil
		}

		w.parallelWg.Wait()
		defer w.cancel()

		ctxErr := ctx.Err()
		if forced || w.uploadErrs.Has() || aborted || interrupted || ctxErr != nil {
			var err error
			if w.uploadErrs.Has() {
				err = w.uploadErrs.LoadOnce()
			} else if !forced && ctxErr != nil {
				err = ctxErr
			} else if interrupted && !aborted {
				err = errWriterClosed
			}
			if abortErr := w.abort(); abortErr != nil {
				err = errors.Join(err, abortErr)
			}
			return err
		}

		err := w.complete()
		if err != nil {
			if abortErr := w.abort(); abortErr != nil {
				err = errors.Join(err, abortErr)
			}
		}
		return err
	})
	return w
}

type uploadPartReq struct {
	b      []byte
	partNo int
}

var errWriterClosed = errors.New("multipart writer closed")

type uploadPartResult struct {
	err   error
	part  Part
	block string

	partNo int
}

func (w *MultiPartWriter) Write(p []byte) (int, error) {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()

	if w.closed {
		return 0, errWriterClosed
	}
	select {
	case <-w.ctx.Done():
		if err := w.uploadErrs.Load(); err != nil {
			return 0, err
		}
		return 0, w.ctx.Err()
	case <-w.closeCh:
		if len(p) > 0 {
			w.aborted = true
		}
		return 0, errWriterClosed
	default:
	}

	if err := w.uploadErrs.Load(); err != nil {
		return 0, err
	}

	if len(p) == 0 {
		return 0, nil
	}

	if err := w.initLocked(); err != nil {
		return 0, err
	}

	if w.cfg.Parallel > 1 {
		var b []byte
		select {
		case b = <-w.bufCh:
			if cap(b) < len(p) {
				b = make([]byte, len(p))
			}
		default:
			b = make([]byte, len(p))
		}

		b = b[:len(p)]
		copy(b, p)
		req := &uploadPartReq{partNo: w.curPartNo, b: b}

		select {
		case <-w.closeCh:
			w.recycleBuf(b)
			w.aborted = true
			return 0, errWriterClosed
		default:
		}

		select {
		case w.parallelUploadPartReqCh <- req:
			w.curPartNo++
			return len(p), nil
		case <-w.ctx.Done():
			w.recycleBuf(b)
			if err := w.uploadErrs.Load(); err != nil {
				return 0, err
			}
			return 0, w.ctx.Err()
		case <-w.closeCh:
			w.recycleBuf(b)
			w.aborted = true
			return 0, errWriterClosed
		}
	}

	r := w.retryUploadPart(w.curPartNo, p)
	w.curPartNo++
	if r.err != nil {
		w.uploadErrs.Add(errs.Wrap(r.err, "upload part failed"))
		return 0, w.uploadErrs.Load()
	}
	w.handleResult(r)

	return len(p), nil
}

func (w *MultiPartWriter) handleParallelResult(r uploadPartResult, workerID int) {
	if r.err != nil {
		if errors.Is(r.err, context.Canceled) && w.uploadErrs.Has() {
			return
		}
		w.uploadErrs.Add(errs.Wrapf(r.err, "upload worker %d failed", workerID))
		w.cancel()
		return
	}

	w.mu.Lock()
	w.parallelResult = append(w.parallelResult, r)
	w.mu.Unlock()
}

func (w *MultiPartWriter) handleResult(r uploadPartResult) {
	if w.isBlob {
		w.blockList = append(w.blockList, r.block)
	} else {
		w.parts = append(w.parts, r.part)
	}
}

func (w *MultiPartWriter) Close() error {
	return w.closeOnce()
}

func (w *MultiPartWriter) CloseWithError(err error) error {
	if err != nil {
		w.forceAborted.Store(true)
	}
	return w.closeOnce()
}

func (w *MultiPartWriter) initLocked() error {
	if w.initialized {
		return nil
	}

	if !w.isBlob {
		uploadID, err := w.initMultiPart()
		if err != nil {
			return errs.Wrap(err, "init multi part failed")
		}
		w.uploadID = uploadID
	}

	w.initialized = true
	w.curPartNo = 1

	select {
	case <-w.closeCh:
		w.aborted = true
		return errWriterClosed
	case <-w.ctx.Done():
		return w.ctx.Err()
	default:
	}

	if w.cfg.Parallel > 1 {
		w.bufCh = make(chan []byte, w.cfg.Parallel+1)
		w.parallelWg.Add(w.cfg.Parallel)
		w.parallelUploadPartReqCh = make(chan *uploadPartReq)
		for i := range w.cfg.Parallel {
			go w.uploadWorker(i)
		}
	}

	return nil
}

func (w *MultiPartWriter) uploadWorker(workerID int) {
	defer w.parallelWg.Done()
	for {
		select {
		case <-w.closeCh:
			return
		case req := <-w.parallelUploadPartReqCh:
			if w.uploadErrs.Has() {
				w.recycleBuf(req.b)
				continue
			}
			select {
			case <-w.ctx.Done():
				w.recycleBuf(req.b)
				w.uploadErrs.Add(w.ctx.Err())
				continue
			default:
			}

			r := w.retryUploadPart(req.partNo, req.b)
			w.recycleBuf(req.b)
			w.handleParallelResult(r, workerID)
		}
	}
}

func (w *MultiPartWriter) recycleBuf(b []byte) {
	select {
	case w.bufCh <- b:
	default:
	}
}

func (w *MultiPartWriter) abort() error {
	if w.isBlob || w.uploadID == "" {
		return nil
	}

	var (
		respStatusCode int
		respBody       = bytes.NewBuffer(nil)
	)
	reqURL := appendQuery(w.cfg.URL, "uploadId="+url.QueryEscape(w.uploadID))
	err := retry.Do(
		func() error {
			respBody.Reset()
			respStatusCode = 0
			return httpc.DoTimeout(context.Background(), w.cfg.Timeout, http.MethodDelete, reqURL,
				httpc.ReqOptionFunc(w.addAuth),
				httpc.CheckStatusCode(respBody, &respStatusCode, http.StatusNoContent, http.StatusOK, http.StatusNotFound),
			)
		},
		retry.LastErrorOnly(true),
		retry.Attempts(uint(w.cfg.Retry)),
		retry.RetryIf(retryable),
	)
	if err != nil {
		return errs.Wrapf(err, "retry do abort multipart request fail, resp status code: %d, resp body: %s", respStatusCode, respBody.String())
	}
	return nil
}

func (w *MultiPartWriter) complete() error {
	if w.cfg.Parallel > 1 {
		slices.SortFunc(w.parallelResult, func(a, b uploadPartResult) int {
			return a.partNo - b.partNo
		})
		if w.isBlob {
			w.blockList = make([]string, len(w.parallelResult))
			for i := range w.parallelResult {
				w.blockList[i] = w.parallelResult[i].block
			}
		} else {
			w.parts = make([]Part, len(w.parallelResult))
			for i := range w.parallelResult {
				w.parts[i] = w.parallelResult[i].part
			}
		}
	}

	if len(w.blockList) == 0 && len(w.parts) == 0 {
		if !w.isBlob && w.uploadID != "" {
			return w.abort()
		}
		return nil
	}

	var (
		reqURL          string
		body            any
		checkStatusCode int
		respStatusCode  int
		respBody        = bytes.NewBuffer(nil)
		contentType     string
		method          string
	)

	if w.isBlob {
		reqURL = appendQuery(w.cfg.URL, "comp=blocklist")
		checkStatusCode = http.StatusCreated
		body = &BlockList{Latest: w.blockList}
		contentType = httpu.MIMEPlainUTF8
		method = http.MethodPut
	} else {
		reqURL = appendQuery(w.cfg.URL, "uploadId="+url.QueryEscape(w.uploadID))
		checkStatusCode = http.StatusOK
		body = &CompleteMultipartUpload{Parts: w.parts}
		contentType = httpu.MIMEXML
		method = http.MethodPost
	}

	err := retry.Do(
		func() error {
			respBody.Reset()
			respStatusCode = 0
			opts := []httpc.Option{
				httpc.WithBodyMarshal(body, contentType, xml.Marshal),
				httpc.ReqOptionFunc(w.addAuth),
				httpc.CheckStatusCode(respBody, &respStatusCode, checkStatusCode),
			}
			if !w.isBlob {
				opts = append(opts, httpc.ToWriter(respBody, nil))
			}
			if err := httpc.DoTimeout(w.ctx, w.cfg.Timeout, method, reqURL, opts...); err != nil {
				return err
			}
			if !w.isBlob && bytes.Contains(respBody.Bytes(), []byte("<Error>")) {
				return errs.Errorf("complete multipart returned error body: %s", respBody.String())
			}
			return nil
		},
		retry.LastErrorOnly(true),
		retry.Attempts(uint(w.cfg.Retry)),
		retry.RetryIf(retryable),
		retry.Context(w.ctx),
	)

	if err != nil {
		return errs.Wrapf(err, "retry do complete multipart request fail, resp status code: %d, resp body: %s", respStatusCode, respBody.String())
	}
	return nil
}

func (w *MultiPartWriter) addAuth(req *http.Request) error {
	return ossutil.Sign(req, w.cfg.Ak, w.cfg.Sk, w.cfg.Region)
}

func (w *MultiPartWriter) initMultiPart() (string, error) {
	var (
		respStatusCode int
		respBody       = bytes.NewBuffer(nil)
	)
	result := &InitiateMultipartUploadResult{}
	reqURL := appendQuery(w.cfg.URL, "uploads")
	err := retry.Do(
		func() error {
			respBody.Reset()
			respStatusCode = 0
			return httpc.PostTimeout(w.ctx, w.cfg.Timeout, reqURL,
				httpc.ReqOptionFunc(w.addAuth),
				httpc.CheckStatusCode(respBody, &respStatusCode, http.StatusOK),
				httpc.ToWriter(respBody, nil),
			)
		},
		retry.LastErrorOnly(true),
		retry.Attempts(uint(w.cfg.Retry)),
		retry.RetryIf(retryable),
		retry.Context(w.ctx),
	)

	if err != nil {
		return "", errs.Wrapf(err, "retry do init multipart request failed, resp status code: %d, resp body: %s", respStatusCode, respBody.String())
	}

	err = xml.Unmarshal(respBody.Bytes(), result)
	if err != nil {
		return "", errs.Wrap(err, "xml unmarshal fail")
	}

	if result.UploadID == "" {
		return "", errs.Errorf("empty upload id, resp body: %s", respBody.String())
	}

	return result.UploadID, nil
}

func (w *MultiPartWriter) retryUploadPart(partNo int, b []byte) uploadPartResult {
	r := uploadPartResult{partNo: partNo}
	err := retry.Do(
		func() error {
			r = w.uploadPart(partNo, httpc.WithBody(b))
			return r.err
		},
		retry.Attempts(uint(w.cfg.Retry)),
		retry.LastErrorOnly(true),
		retry.RetryIf(retryable),
		retry.Context(w.ctx),
	)
	if err != nil && r.err == nil {
		r.err = err
	}
	return r
}

func (w *MultiPartWriter) uploadPart(partNo int, opts ...httpc.Option) uploadPartResult {
	var (
		reqURL         string
		checkStatus    httpc.Option
		respStatusCode int
		respBody       = bytes.NewBuffer(nil)
		etag           string
	)
	if w.isBlob {
		blockID := base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "%08d", partNo))
		etag = blockID
		reqURL = appendQuery(w.cfg.URL, fmt.Sprintf("comp=block&blockid=%s", url.QueryEscape(blockID)))
		checkStatus = httpc.CheckStatusCode(respBody, &respStatusCode, http.StatusCreated)
	} else {
		reqURL = appendQuery(w.cfg.URL, fmt.Sprintf("partNumber=%d&uploadId=%s", partNo, url.QueryEscape(w.uploadID)))
		checkStatus = httpc.CheckStatusCode(respBody, &respStatusCode, http.StatusOK)
	}

	err := w.upload(reqURL, append(opts, checkStatus, httpc.RespOptionFunc(func(resp *http.Response) error {
		if !w.isBlob {
			etag = resp.Header.Get(httpu.HeaderETag)
		}
		return nil
	}))...)

	r := uploadPartResult{
		partNo: partNo,
	}
	if err != nil {
		r.err = errs.Wrapf(err, "upload part failed, resp status code: %d, resp body: %s", respStatusCode, respBody.String())
		return r
	}

	if !w.isBlob {
		if etag == "" {
			r.err = errs.Errorf("etag not exists in resp header, resp status code: %d, resp body: %s", respStatusCode, respBody.String())
			return r
		}

		r.part = Part{
			PartNumber: partNo,
			ETag:       etag,
		}
	} else {
		r.block = etag
	}

	return r
}

func (w *MultiPartWriter) upload(reqURL string, opts ...httpc.Option) error {
	allOpts := make([]httpc.Option, 0, len(opts)+1)
	allOpts = append(allOpts, opts...)
	allOpts = append(allOpts, httpc.ReqOptionFunc(w.addAuth))

	return httpc.PutTimeout(w.ctx, w.cfg.Timeout, reqURL, allOpts...)
}

func appendQuery(rawURL, query string) string {
	if strings.ContainsRune(rawURL, '?') {
		return rawURL + "&" + query
	}
	return rawURL + "?" + query
}

var errInvalidNextPosition = errors.New("invalid next append position")

func retryable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, errInvalidNextPosition) {
		return false
	}
	if statusErr, ok := errors.AsType[httpc.StatusCodeError](err); ok {
		code := int(statusErr)
		return code >= http.StatusInternalServerError ||
			code == http.StatusRequestTimeout ||
			code == http.StatusTooManyRequests
	}
	return true
}

type InitiateMultipartUploadResult struct {
	UploadID string `xml:"UploadId"`
}

type CompleteMultipartUpload struct {
	Parts []Part `xml:"Part"`
}

type Part struct {
	ETag       string `xml:"ETag"`
	PartNumber int    `xml:"PartNumber"`
}

type BlockList struct {
	Latest []string `xml:"Latest"`
}
