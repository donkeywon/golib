package oss

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strconv"

	"github.com/avast/retry-go/v4"
	"github.com/donkeywon/golib/errs"
	"github.com/donkeywon/golib/util/httpc"
	"github.com/donkeywon/golib/util/ossutil"
)

// AppendWriter appends chunks to an appendable oss object (S3 append / Azure append blob).
type AppendWriter struct {
	ctx         context.Context
	cfg         Cfg
	cancel      context.CancelFunc
	offset      int64
	isBlob      bool
	blobCreated bool
}

// NewAppendWriter creates an append writer for cfg.URL.
func NewAppendWriter(ctx context.Context, cfg Cfg) *AppendWriter {
	cfg.setDefaults()
	w := &AppendWriter{
		cfg:    cfg,
		isBlob: ossutil.IsAzblob(cfg.URL),
	}
	w.ctx, w.cancel = context.WithCancel(ctx)
	w.offset = cfg.Offset
	if w.offset > 0 {
		w.blobCreated = true
	}
	return w
}

func (w *AppendWriter) Write(p []byte) (int, error) {
	select {
	case <-w.ctx.Done():
		return 0, w.ctx.Err()
	default:
	}

	if len(p) == 0 {
		return 0, nil
	}

	err := w.init()
	if err != nil {
		return 0, err
	}

	err = w.retryAppendPart(p)
	if err != nil {
		return 0, errs.Wrap(err, "append part failed")
	}

	if w.isBlob {
		w.offset += int64(len(p))
	}

	return len(p), nil
}

func (w *AppendWriter) Close() error {
	w.cancel()
	return nil
}

func (w *AppendWriter) init() error {
	if !w.isBlob || w.blobCreated {
		return nil
	}
	err := retry.Do(
		func() error { return ossutil.CreateAppendBlob(w.ctx, w.cfg.URL, w.cfg.Ak, w.cfg.Sk) },
		retry.Attempts(uint(w.cfg.Retry)),
		retry.LastErrorOnly(true),
		retry.Context(w.ctx),
		retry.RetryIf(retryable),
	)
	if err != nil {
		return errs.Wrap(err, "create append blob failed")
	}
	w.blobCreated = true
	return nil
}

func (w *AppendWriter) addAuth(req *http.Request) error {
	return ossutil.Sign(req, w.cfg.Ak, w.cfg.Sk, w.cfg.Region)
}

func (w *AppendWriter) retryAppendPart(p []byte) error {
	return retry.Do(
		func() error {
			return w.appendPart(httpc.WithBody(p))
		},
		retry.Attempts(uint(w.cfg.Retry)),
		retry.LastErrorOnly(true),
		retry.Context(w.ctx),
		retry.RetryIf(retryable),
	)
}

func (w *AppendWriter) appendPart(opts ...httpc.Option) error {
	var (
		url            string
		respBody       = bytes.NewBuffer(nil)
		respStatusCode int
		err            error
		allOpts        = make([]httpc.Option, 0, len(opts)+6)
	)

	allOpts = append(allOpts, opts...)
	if w.isBlob {
		url = appendQuery(w.cfg.URL, "comp=appendblock")
		allOpts = append(allOpts,
			httpc.WithHeaders(ossutil.HeaderAzblobAppendPositionHeader, strconv.FormatInt(w.offset, 10)),
			httpc.CheckStatusCode(respBody, &respStatusCode, http.StatusCreated),
		)
	} else {
		url = appendQuery(w.cfg.URL, fmt.Sprintf("append&position=%d", w.offset))
		allOpts = append(allOpts, httpc.CheckStatusCode(respBody, &respStatusCode, http.StatusOK))
	}

	var header http.Header
	allOpts = append(allOpts, httpc.ReqOptionFunc(w.addAuth), httpc.RespOptionFunc(func(resp *http.Response) error {
		header = resp.Header
		return nil
	}))
	err = w.append(url, allOpts...)
	if err != nil {
		return errs.Wrapf(err, "append failed with max retry, offset: %d, resp status code: %d, resp body: %s", w.offset, respStatusCode, respBody.String())
	}

	if w.isBlob {
		return nil
	}

	pos, exists, err := ossutil.GetNextPositionFromResponseHeader(header)
	if err != nil {
		return errs.Wrapf(errInvalidNextPosition, "failed to get next position from response: %v", err)
	}
	if !exists {
		return errs.Wrap(errInvalidNextPosition, "next position not exists in response")
	}
	w.offset = int64(pos)
	return nil
}

func (w *AppendWriter) append(url string, opts ...httpc.Option) error {
	if w.isBlob {
		return httpc.PutTimeout(w.ctx, w.cfg.Timeout, url, opts...)
	}
	return httpc.PostTimeout(w.ctx, w.cfg.Timeout, url, opts...)
}

func (w *AppendWriter) Offset() int64 {
	return w.offset
}
