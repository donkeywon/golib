package oss

import (
	"context"
	"net/http"

	"github.com/donkeywon/golib/httpio"
	"github.com/donkeywon/golib/util/httpc"
	"github.com/donkeywon/golib/util/ossutil"
)

// Reader streams an object over HTTP with request signing.
// for S3-compatible object storage
// (AWS S3, Aliyun OSS, Huawei OBS, Azure Blob, MinIO) with built-in request signing.
type Reader struct {
	*httpio.Reader
}

// NewReader creates a Reader for the object.
func NewReader(ctx context.Context, cfg Cfg, opts ...httpc.Option) *Reader {
	r := &Reader{}
	cfg.setDefaults()
	allHttpcOptions := make([]httpc.Option, 0, 1+len(opts))
	allHttpcOptions = append(allHttpcOptions, httpc.ReqOptionFunc(func(r *http.Request) error {
		return ossutil.Sign(r, cfg.Ak, cfg.Sk, cfg.Region)
	}))
	allHttpcOptions = append(allHttpcOptions, opts...)

	r.Reader = httpio.NewReader(ctx,
		cfg.URL,
		httpio.Offset(cfg.Offset),
		httpio.Retry(cfg.Retry),
		httpio.WithResponseHeaderTimeout(cfg.Timeout),
		httpio.WithHTTPOptions(allHttpcOptions...),
	)
	return r
}
