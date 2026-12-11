package httpio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/avast/retry-go/v4"
	"github.com/donkeywon/golib/errs"
	"github.com/donkeywon/golib/util/httpc"
	"github.com/donkeywon/golib/util/httpu"
	"github.com/donkeywon/golib/util/iou"
)

var (
	ErrRangeUnsupported = errors.New("range unsupported")
	ErrObjectChanged    = errors.New("object changed during read")
	ErrUnexpectedRange  = errors.New("unexpected content range")
)

const (
	defaultResponseHeaderTimeout = time.Second * 15
)

type Reader struct {
	url string

	c          *http.Client
	withClient bool

	ctx    context.Context
	cancel context.CancelFunc

	initOnce  func() error
	closeOnce func() error

	offset        int64
	endAtomic     *atomic.Int64
	contentLength int64
	supportRange  bool

	mu         sync.Mutex
	respBody   io.ReadCloser
	noRangeErr error

	etag string

	opt *option
}

func NewReader(ctx context.Context, url string, opts ...Option) *Reader {
	if ctx == nil {
		panic("nil context")
	}

	r := &Reader{
		url:       url,
		opt:       newOption(),
		endAtomic: &atomic.Int64{},
	}
	r.initOnce = sync.OnceValue(r.retryHead)
	r.closeOnce = sync.OnceValue(func() error {
		if !r.withClient {
			defer r.c.CloseIdleConnections()
		}
		r.cancel()

		var err error
		r.mu.Lock()
		if r.respBody != nil {
			err = r.respBody.Close()
		}
		r.mu.Unlock()
		return err
	})

	for _, o := range opts {
		o(r.opt)
	}

	r.ctx, r.cancel = context.WithCancel(ctx)

	r.offset = r.opt.offset
	r.endAtomic.Store(-1)
	if r.opt.limit > 0 {
		r.endAtomic.Store(r.opt.offset + r.opt.limit)
	}

	if r.opt.client != nil {
		r.c = r.opt.client
		r.withClient = true
	} else {
		var trans *http.Transport
		if base, ok := http.DefaultTransport.(*http.Transport); ok {
			trans = base.Clone()
		} else {
			trans = &http.Transport{
				Proxy:                 http.ProxyFromEnvironment,
				DialContext:           defaultTransportDialContext(&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}),
				ForceAttemptHTTP2:     true,
				IdleConnTimeout:       90 * time.Second,
				TLSHandshakeTimeout:   10 * time.Second,
				ExpectContinueTimeout: 1 * time.Second,
			}
		}
		trans.MaxIdleConns = 4
		trans.MaxIdleConnsPerHost = 4
		trans.MaxConnsPerHost = 4
		trans.ResponseHeaderTimeout = defaultResponseHeaderTimeout

		if r.opt.responseHeaderTimeout > 0 {
			trans.ResponseHeaderTimeout = r.opt.responseHeaderTimeout
		}
		r.c = &http.Client{
			Transport: trans,
		}
	}

	return r
}

func defaultTransportDialContext(dialer *net.Dialer) func(context.Context, string, string) (net.Conn, error) {
	return dialer.DialContext
}

func (r *Reader) Read(p []byte) (int, error) {
	select {
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	default:
	}

	if len(p) == 0 {
		return 0, nil
	}

	err := r.initOnce()
	if err != nil {
		return 0, err
	}

	if !r.supportRange {
		return r.readNoRange(p)
	}

	return r.retryReadFromRemain(p)
}

func (r *Reader) readNoRange(p []byte) (n int, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.noRangeErr != nil {
		return 0, r.noRangeErr
	}
	if r.opt.offset > 0 {
		return 0, ErrRangeUnsupported
	}

	var remain int64
	if r.opt.limit > 0 {
		if remain = r.endAtomic.Load() - r.Offset(); remain <= 0 {
			if r.respBody != nil {
				_ = r.respBody.Close()
				r.respBody = nil
			}
			r.noRangeErr = io.EOF
			return 0, io.EOF
		}
		p = p[:min(int64(len(p)), remain)]
	}

	if r.respBody == nil {
		var getErr error
		r.respBody, getErr = r.retryGetNoRange()
		if getErr != nil {
			return 0, getErr
		}
	}

	n, err = r.respBody.Read(p)
	newOffset := atomic.AddInt64(&r.offset, int64(n))
	if err != nil {
		_ = r.respBody.Close()
		r.respBody = nil
		r.noRangeErr = err
	} else if r.opt.limit > 0 && newOffset >= r.endAtomic.Load() {
		_ = r.respBody.Close()
		r.respBody = nil
		r.noRangeErr = io.EOF
	}
	return n, err
}

func (r *Reader) ReadAt(p []byte, offset int64) (int, error) {
	if offset < 0 {
		return 0, errors.New("httpio.Reader.ReadAt: negative offset")
	}
	select {
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	default:
	}

	if len(p) == 0 {
		return 0, nil
	}

	err := r.initOnce()
	if err != nil {
		return 0, err
	}
	if !r.supportRange {
		return 0, ErrRangeUnsupported
	}

	if offset >= r.endAtomic.Load() {
		return 0, io.EOF
	}

	var nr int
	err = retry.Do(
		func() error {
			nr = 0
			return r.getPart(offset, int64(len(p)), httpc.ToBytes(&nr, p))
		},
		retry.Attempts(uint(r.opt.retry)),
		retry.LastErrorOnly(true),
		retry.RetryIf(retryable),
		retry.Context(r.ctx),
	)
	if err == nil && nr < len(p) {
		return nr, io.EOF
	}
	return nr, err
}

func (r *Reader) Close() error {
	return r.closeOnce()
}

func (r *Reader) WriteTo(w io.Writer) (int64, error) {
	select {
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	default:
	}

	err := r.initOnce()
	if err != nil {
		return 0, err
	}

	if r.supportRange {
		return r.retryRemainWriteTo(w)
	}

	if r.opt.offset > 0 {
		return 0, ErrRangeUnsupported
	}

	respBody, err := r.retryGetNoRange()
	if err != nil {
		return 0, err
	}
	defer respBody.Close()

	var nw int64
	if r.opt.limit > 0 {
		nw, err = io.CopyN(w, respBody, r.opt.limit)
		if err == io.EOF {
			err = nil
		}
	} else {
		nw, err = io.Copy(w, respBody)
	}
	atomic.AddInt64(&r.offset, nw)
	return nw, err
}

func (r *Reader) retryHead() error {
	return retry.Do(func() error {
		return r.head()
	}, retry.Attempts(uint(r.opt.retry)), retry.LastErrorOnly(true), retry.RetryIf(retryable), retry.Context(r.ctx))
}

type writeError struct {
	err error
}

func (e writeError) Error() string { return e.err.Error() }
func (e writeError) Unwrap() error { return e.err }

type readErrTracker struct {
	r   io.Reader
	err error
}

func (t *readErrTracker) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if err != nil && err != io.EOF {
		t.err = err
	}
	return n, err
}

func (t *readErrTracker) isReadErr(err error) bool {
	return t.err != nil && errors.Is(err, t.err)
}

func retryable(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := errors.AsType[writeError](err); ok {
		return false
	}
	if errors.Is(err, ErrObjectChanged) || errors.Is(err, ErrUnexpectedRange) {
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

func retryableWithoutEOF(err error) bool {
	return err != io.EOF && retryable(err)
}

func (r *Reader) head() error {
	var (
		headerAcceptRange string
		contentLength     int64
	)
	allOpts := make([]httpc.Option, 0, len(r.opt.httpOptions)+4)
	allOpts = append(allOpts, r.opt.httpOptions...)
	allOpts = append(allOpts,
		httpc.CheckStatusCode(nil, nil, http.StatusOK),
		httpc.GetHeader(httpu.HeaderETag, &r.etag),
		httpc.GetHeader(httpu.HeaderAcceptRanges, &headerAcceptRange),
		httpc.GetContentLength(&contentLength),
	)
	err := httpc.DoWithClient(r.ctx, http.MethodHead, r.url, r.c, allOpts...)
	if err != nil {
		return errs.Wrap(err, "head failed")
	}

	r.contentLength = contentLength
	if contentLength >= 0 {
		end := r.endAtomic.Load()
		if end < 0 || end > contentLength {
			r.endAtomic.Store(contentLength)
		}
		if headerAcceptRange == "bytes" {
			r.supportRange = true
		}
	}
	return nil
}

func (r *Reader) retryRemainWriteTo(w io.Writer) (int64, error) {
	var nw int64
	err := retry.Do(
		func() error {
			n, err := r.remainWriteTo(w)
			nw += n
			atomic.AddInt64(&r.offset, n)
			return err
		},
		retry.Attempts(uint(r.opt.retry)),
		retry.LastErrorOnly(true),
		retry.RetryIf(retryable),
		retry.Context(r.ctx),
	)
	if we, ok := errors.AsType[writeError](err); ok {
		return nw, we.err
	}
	return nw, err
}

func (r *Reader) remainWriteTo(w io.Writer) (n int64, err error) {
	respBody, err := r.getRemain()
	if errors.Is(err, io.EOF) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer respBody.Close()

	tr := &readErrTracker{r: respBody}
	n, err = io.Copy(w, tr)
	if err != nil && !tr.isReadErr(err) {
		return n, writeError{err: err}
	}
	return n, err
}

func (r *Reader) retryReadFromRemain(p []byte) (int, error) {
	var nr int
	err := retry.Do(
		func() error {
			n, err := r.readFromRemain(p)
			p = p[n:]
			nr += n
			return err
		},
		retry.Attempts(uint(r.opt.retry)),
		retry.RetryIf(retryableWithoutEOF),
		retry.LastErrorOnly(true),
		retry.Context(r.ctx),
	)
	return nr, err
}

func (r *Reader) readFromRemain(p []byte) (n int, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.respBody == nil {
		r.respBody, err = r.getRemain()
		if err != nil {
			r.respBody = nil
			return 0, err
		}
	}

	n, err = iou.ReadFill(p, r.respBody)
	atomic.AddInt64(&r.offset, int64(n))
	if err != nil {
		r.respBody.Close()
		r.respBody = nil
	}
	return n, err
}

func (r *Reader) getRemain() (io.ReadCloser, error) {
	var respBody io.ReadCloser
	n := r.Len()
	if n <= 0 {
		return nil, io.EOF
	}
	err := r.getPart(r.Offset(), n, httpc.DetachBody(&respBody))
	if err != nil {
		if respBody != nil {
			respBody.Close()
		}
		return nil, err
	}
	return respBody, nil
}

func (r *Reader) getPart(offset int64, n int64, opts ...httpc.Option) error {
	end := min(offset+n-1, r.endAtomic.Load()-1)
	ranges := fmt.Sprintf("bytes=%d-%d", offset, end)

	codes := []int{http.StatusPartialContent}
	if offset == 0 && end == r.contentLength-1 {
		codes = append(codes, http.StatusOK)
	}

	allOpts := make([]httpc.Option, 0, len(r.opt.httpOptions)+len(opts)+4)
	allOpts = append(allOpts, httpc.WithHeaders("Range", ranges))
	allOpts = append(allOpts, httpc.CheckStatusCode(nil, nil, codes...))
	allOpts = append(allOpts, httpc.RespOptionFunc(checkRangeStart(offset)))
	allOpts = append(allOpts, httpc.RespOptionFunc(r.checkETag))
	allOpts = append(allOpts, r.opt.httpOptions...)
	allOpts = append(allOpts, opts...)

	return httpc.DoWithClient(r.ctx, http.MethodGet, r.url, r.c, allOpts...)
}

func checkRangeStart(offset int64) func(*http.Response) error {
	return func(resp *http.Response) error {
		if resp.StatusCode != http.StatusPartialContent {
			return nil
		}
		cr := resp.Header.Get("Content-Range")
		start, ok := parseContentRangeStart(cr)
		if ok && start != offset {
			return errs.Wrapf(ErrUnexpectedRange, "content range %q, want start %d", cr, offset)
		}
		return nil
	}
}

func parseContentRangeStart(cr string) (int64, bool) {
	rest, ok := strings.CutPrefix(cr, "bytes ")
	if !ok {
		return 0, false
	}
	dash := strings.IndexByte(rest, '-')
	if dash <= 0 {
		return 0, false
	}
	start, err := strconv.ParseInt(rest[:dash], 10, 64)
	if err != nil {
		return 0, false
	}
	return start, true
}

func (r *Reader) checkETag(resp *http.Response) error {
	if r.etag == "" {
		return nil
	}
	etag := resp.Header.Get(httpu.HeaderETag)
	if r.etag != etag {
		return errs.Wrapf(ErrObjectChanged, "etag changed: want %s, got %s", r.etag, etag)
	}
	return nil
}

func (r *Reader) retryGetNoRange() (io.ReadCloser, error) {
	var respBody io.ReadCloser
	err := retry.Do(
		func() error {
			return r.get(httpc.DetachBody(&respBody))
		},
		retry.Attempts(uint(r.opt.retry)),
		retry.LastErrorOnly(true),
		retry.Context(r.ctx),
		retry.RetryIf(retryable),
		retry.OnRetry(func(attempt uint, err error) {
			if respBody != nil {
				respBody.Close()
				respBody = nil
			}
		}),
	)
	if err != nil {
		if respBody != nil {
			respBody.Close()
		}
		return nil, err
	}
	return respBody, nil
}

func (r *Reader) get(opts ...httpc.Option) error {
	allOpts := make([]httpc.Option, 0, len(r.opt.httpOptions)+len(opts)+1)
	allOpts = append(allOpts, httpc.CheckStatusCode(nil, nil, http.StatusOK))
	allOpts = append(allOpts, r.opt.httpOptions...)
	allOpts = append(allOpts, opts...)
	return httpc.DoWithClient(r.ctx, http.MethodGet, r.url, r.c, allOpts...)
}

// Offset is current offset of read.
func (r *Reader) Offset() int64 {
	return atomic.LoadInt64(&r.offset)
}

// Len returns content length need read, -1 means unknown.
func (r *Reader) Len() int64 {
	end := r.endAtomic.Load()
	if end < 0 {
		return -1
	}
	return max(end-r.Offset(), 0)
}

func (r *Reader) Size() int64 {
	end := r.endAtomic.Load()
	if end < 0 {
		return -1
	}
	return max(end-r.opt.offset, 0)
}
