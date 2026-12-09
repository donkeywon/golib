package httpu

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
)

type RecordResponseWriter struct {
	http.ResponseWriter

	statusCode int
	nw         int
}

func NewRecordResponseWriter(w http.ResponseWriter) *RecordResponseWriter {
	return &RecordResponseWriter{
		ResponseWriter: w,
		statusCode:     http.StatusOK,
		nw:             -1,
	}
}

func (rp *RecordResponseWriter) WriteHeader(statusCode int) {
	if rp.Written() {
		return
	}
	if statusCode < 100 || statusCode > 999 {
		panic(fmt.Sprintf("invalid http response status code: %d", statusCode))
	}

	rp.ResponseWriter.WriteHeader(statusCode)
	if statusCode <= 199 && statusCode != http.StatusSwitchingProtocols {
		return
	}

	rp.statusCode = statusCode
	rp.nw = 0
}

func (rp *RecordResponseWriter) Write(data []byte) (int, error) {
	if !rp.Written() {
		rp.WriteHeader(http.StatusOK)
	}

	nw, err := rp.ResponseWriter.Write(data)
	rp.nw += nw
	return nw, err
}

func (rp *RecordResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(rp.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	if !rp.Written() {
		rp.nw = 0
	}
	return conn, rw, nil
}

func (rp *RecordResponseWriter) Flush() {
	if !rp.Written() {
		rp.WriteHeader(http.StatusOK)
	}
	_ = http.NewResponseController(rp.ResponseWriter).Flush()
}

func (rp *RecordResponseWriter) Written() bool {
	return rp.nw != -1
}

func (rp *RecordResponseWriter) Size() int {
	if !rp.Written() {
		return 0
	}
	return rp.nw
}

func (rp *RecordResponseWriter) Status() int {
	return rp.statusCode
}

func (rp *RecordResponseWriter) Unwrap() http.ResponseWriter {
	return rp.ResponseWriter
}
