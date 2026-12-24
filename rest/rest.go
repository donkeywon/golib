package rest

import (
	"net/http"

	"github.com/donkeywon/golib/util/httpu"
)

type Code int

const (
	CodeOK Code = iota
	CodeFail
)

type Response[D any] struct {
	Code Code   `json:"code,omitzero"`
	Msg  string `json:"msg,omitzero"`
	Data D      `json:"data"`
}

type respNoData struct {
	Code Code   `json:"code,omitzero"`
	Msg  string `json:"msg,omitzero"`
}

func Resp(w http.ResponseWriter, statusCode int, code Code, msg string) {
	httpu.RespJSON(w, statusCode, &respNoData{Code: code, Msg: msg})
}

func RespData[D any](w http.ResponseWriter, statusCode int, code Code, msg string, data D) {
	httpu.RespJSON(w, statusCode, &Response[D]{Code: code, Msg: msg, Data: data})
}

func RespOK(w http.ResponseWriter) {
	Resp(w, http.StatusOK, CodeOK, "")
}

func RespOKMsg(w http.ResponseWriter, msg string) {
	Resp(w, http.StatusOK, CodeOK, msg)
}

func RespOKData[D any](w http.ResponseWriter, data D) {
	RespData(w, http.StatusOK, CodeOK, "", data)
}

func RespOKMsgData[D any](w http.ResponseWriter, msg string, data D) {
	RespData(w, http.StatusOK, CodeOK, msg, data)
}

func RespFail(w http.ResponseWriter, msg string) {
	Resp(w, http.StatusOK, CodeFail, msg)
}

func RespFailData[D any](w http.ResponseWriter, msg string, data D) {
	RespData(w, http.StatusOK, CodeFail, msg, data)
}

func RespBadRequest(w http.ResponseWriter, msg string) {
	Resp(w, http.StatusBadRequest, CodeFail, msg)
}

func RespUnauthorized(w http.ResponseWriter, msg string) {
	Resp(w, http.StatusUnauthorized, CodeFail, msg)
}

func RespForbidden(w http.ResponseWriter, msg string) {
	Resp(w, http.StatusForbidden, CodeFail, msg)
}

func RespNotFound(w http.ResponseWriter, msg string) {
	Resp(w, http.StatusNotFound, CodeFail, msg)
}

func RespError(w http.ResponseWriter, msg string) {
	Resp(w, http.StatusInternalServerError, CodeFail, msg)
}
