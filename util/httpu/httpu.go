package httpu

import (
	"bufio"
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"net/http"

	"github.com/donkeywon/golib/errs"
	"github.com/donkeywon/golib/util/conv"
	"github.com/donkeywon/golib/util/jsons"
	"github.com/goccy/go-json/v2"
	"github.com/goccy/go-yaml"
)

const (
	HeaderContentType       = "Content-Type"
	HeaderContentLength     = "Content-Length"
	HeaderAcceptRanges      = "Accept-Ranges"
	HeaderETag              = "ETag"
	HeaderAuthorization     = "Authorization"
	HeaderDate              = "Date"
	HeaderContentEncoding   = "Content-Encoding"
	HeaderContentLanguage   = "Content-Language"
	HeaderContentMD5        = "Content-MD5"
	HeaderIfModifiedSince   = "If-Modified-Since"
	HeaderIfMatch           = "If-Match"
	HeaderIfNoneMatch       = "If-None-Match"
	HeaderIfUnmodifiedSince = "If-Unmodified-Since"
	HeaderRange             = "Range"
	HeaderTransferEncoding  = "Transfer-Encoding"
	HeaderServer            = "Server"
	HeaderUserAgent         = "User-Agent"
	HeaderAccept            = "Accept"
	HeaderXForwardedFor     = "X-Forwarded-For"
	HeaderXRealIP           = "X-Real-Ip"

	MIMEHTML              = "text/html"
	MIMEHTMLUTF8          = "text/html; charset=utf-8"
	MIMEJSON              = "application/json"
	MIMEJSONUTF8          = "application/json; charset=utf-8"
	MIMEXML               = "application/xml"
	MIMEXML2              = "text/xml"
	MIMEPlain             = "text/plain"
	MIMEPlainUTF8         = "text/plain; charset=utf-8"
	MIMEPOSTForm          = "application/x-www-form-urlencoded"
	MIMEMultipartPOSTForm = "multipart/form-data"
	MIMEPROTOBUF          = "application/x-protobuf"
	MIMEMSGPACK           = "application/x-msgpack"
	MIMEMSGPACK2          = "application/msgpack"
	MIMEYAML              = "application/x-yaml"
	MIMEYAML2             = "application/yaml"
	MIMETOML              = "application/toml"
)

func RespBytes(w http.ResponseWriter, statusCode int, bs []byte, headersKV ...string) {
	setHeaders(w, headersKV...)
	w.WriteHeader(statusCode)
	_, err := w.Write(bs)
	if err != nil {
		panic(errs.Wrap(err, "write data to http response failed"))
	}
}

func RespString(w http.ResponseWriter, statusCode int, str string, headersKV ...string) {
	RespBytes(w, statusCode, conv.String2Bytes(str), headersKV...)
}

func RespReader(w http.ResponseWriter, statusCode int, r io.Reader, headersKV ...string) {
	setHeaders(w, headersKV...)
	w.WriteHeader(statusCode)
	_, err := io.Copy(w, r)
	if err != nil {
		panic(errs.Wrap(err, "copy reader to http response body failed"))
	}
}

func RespJSON(w http.ResponseWriter, statusCode int, data any, headersKV ...string) {
	RespEncoder(w, statusCode, data, MIMEJSON, func(w io.Writer, a any) error { return jsons.MarshalWrite(w, a) }, headersKV...)
}

func RespYAML(w http.ResponseWriter, statusCode int, data any, headersKV ...string) {
	RespEncoder(w, statusCode, data, MIMEYAML, func(w io.Writer, a any) error { return yaml.NewEncoder(w).Encode(data) }, headersKV...)
}

func RespEncoder(w http.ResponseWriter, statusCode int, data any, mime string, encode func(io.Writer, any) error, headersKV ...string) {
	setHeaders(w, headersKV...)
	setContentTypeHeader(w, mime)
	if data == nil {
		RespBytes(w, statusCode, nil, headersKV...)
		return
	}

	var buf bytes.Buffer
	if err := encode(&buf, data); err != nil {
		panic(errs.Wrap(err, "encode http response data failed"))
	}

	w.WriteHeader(statusCode)
	_, err := w.Write(buf.Bytes())
	if err != nil {
		panic(errs.Wrap(err, "write encoded http response data failed"))
	}
}

func setHeaders(w http.ResponseWriter, headersKV ...string) {
	if len(headersKV)%2 == 1 {
		panic("odd header kvs")
	}
	for i := 1; i < len(headersKV); i += 2 {
		w.Header().Add(headersKV[i-1], headersKV[i])
	}
}

func setContentTypeHeader(w http.ResponseWriter, t string) {
	ct := w.Header().Get(HeaderContentType)
	if ct == "" {
		w.Header().Set(HeaderContentType, t)
	}
}

func ReqToJSON(r *http.Request, obj any, opt ...json.Options) error {
	if r.Body == nil || r.Body == http.NoBody {
		return nil
	}
	br := bufio.NewReader(r.Body)
	_, err := br.Peek(1)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	return jsons.UnmarshalRead(br, obj, opt...)
}

func ReqToXML(r *http.Request, obj any) error {
	if r.Body == nil || r.Body == http.NoBody {
		return nil
	}
	err := xml.NewDecoder(r.Body).Decode(obj)
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

func ReqToYAML(r *http.Request, obj any) error {
	if r.Body == nil || r.Body == http.NoBody {
		return nil
	}
	err := yaml.NewDecoder(r.Body).Decode(obj)
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}
