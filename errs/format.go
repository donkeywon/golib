package errs

import (
	"bytes"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const (
	_errsPrefix    = "multi error occurred:"
	_errsSeparator = "- "
	_errsIndent    = "  "
	maxErrDepth    = 64
)

type wrappedErr interface {
	Unwrap() error
}

type wrappedErrs interface {
	Unwrap() []error
}

type anotherWrappedErrs interface {
	WrappedErrors() []error
}

type stackTracer interface {
	Stack() []uintptr
}

type errFmtState struct{ *buffer }

var _ fmt.State = errFmtState{}

func (errFmtState) Flag(c int) bool                { return c == '+' }
func (errFmtState) Width() (wid int, ok bool)      { return 0, false }
func (errFmtState) Precision() (prec int, ok bool) { return 0, false }

func writeIndent(w io.Writer, indent string, indentCount int, s string) {
	if indentCount <= 0 {
		_, _ = io.WriteString(w, s)
		return
	}
	for line := range strings.Lines(s) {
		if line != "\n" {
			for range indentCount {
				_, _ = io.WriteString(w, indent)
			}
		}
		_, _ = io.WriteString(w, line)
	}
}

func writeIndentBytes(w io.Writer, indent string, indentCount int, b []byte) {
	if len(b) == 0 {
		return
	}
	if indentCount <= 0 {
		_, _ = w.Write(b)
		return
	}
	for line := range bytes.Lines(b) {
		if len(line) != 1 || line[0] != '\n' {
			for range indentCount {
				_, _ = io.WriteString(w, indent)
			}
		}
		_, _ = w.Write(line)
	}
}

func ErrToStackString(err error) string {
	if err == nil {
		return ""
	}
	buf := getBuffer()
	defer buf.free()
	ErrToStack(err, buf, 0)
	return buf.String()
}

func ErrToStack(err error, w io.Writer, errsDepth int) {
	errToStack(err, w, errsDepth, 0)
}

func errToStack(err error, w io.Writer, errsDepth, depth int) {
	if err == nil {
		return
	}
	if depth >= maxErrDepth {
		writeIndent(w, _errsIndent, errsDepth, err.Error())
		return
	}

	switch terr := err.(type) {
	case *fundamental:
		writeIndent(w, _errsIndent, errsDepth, terr.msg)
		terr.stack.formatWithIndent(w, _errsIndent, errsDepth)

	case *withMessage:
		if terr.cause != nil {
			errToStack(terr.cause, w, errsDepth, depth+1)
		}
		if terr.msg != "" {
			if terr.cause != nil {
				_, _ = io.WriteString(w, "\n")
			}
			writeIndent(w, _errsIndent, errsDepth, "cause: "+terr.msg)
		}

	case *withStack:
		if terr.error != nil {
			errToStack(terr.error, w, errsDepth, depth+1)
		}
		foldAt := min(max(terr.foldAt, 0), len(terr.stack))
		if foldAt == 0 && len(terr.stack) > 0 {
			foldAt = 1
		}
		terr.stack[:foldAt].formatWithIndent(w, _errsIndent, errsDepth)
		if rem := len(terr.stack) - foldAt; rem > 0 {
			_, _ = io.WriteString(w, "\n")
			writeIndent(w, _errsIndent, errsDepth, "\t... "+strconv.Itoa(rem)+" more")
		}

	case wrappedErrs, anotherWrappedErrs:
		var rawErrs []error
		isAnother := false
		if tterr, ok := terr.(wrappedErrs); ok {
			rawErrs = tterr.Unwrap()
		} else {
			rawErrs = terr.(anotherWrappedErrs).WrappedErrors()
			isAnother = true
		}

		nonNil := filterNonNil(rawErrs)
		if len(nonNil) == 0 {
			if msg := terr.Error(); msg != "" {
				writeIndent(w, _errsIndent, errsDepth, msg)
			}
			return
		}
		if len(nonNil) == 1 {
			errToStack(nonNil[0], w, errsDepth, depth+1)
			return
		}

		header := _errsPrefix
		if !isAnother && !isPlainJoinErr(terr, nonNil) {
			header = terr.Error()
		}
		writeIndent(w, _errsIndent, errsDepth, header)
		for _, e := range nonNil {
			_, _ = io.WriteString(w, "\n")
			writeIndent(w, _errsIndent, errsDepth+1, _errsSeparator)

			buf := getBuffer()
			errToStack(e, buf, errsDepth+2, depth+1)
			trimmed := bytes.TrimLeft(buf.Bytes(), " \n")
			if len(trimmed) > 0 {
				_, _ = w.Write(trimmed)
			}
			buf.free()
		}

	case fmt.Formatter:
		buf := getBuffer()
		terr.Format(errFmtState{buf}, 'v')
		writeIndentBytes(w, _errsIndent, errsDepth, bytes.TrimLeft(buf.Bytes(), " \n"))
		buf.free()

	case wrappedErr:
		werr := terr.Unwrap()
		if werr == nil {
			writeIndent(w, _errsIndent, errsDepth, err.Error())
			return
		}
		errToStack(werr, w, errsDepth, depth+1)
		msg := err.Error()
		if innerMsg := werr.Error(); innerMsg != "" {
			if msg == innerMsg {
				return
			}
			prefix, ok := strings.CutSuffix(msg, ": "+innerMsg)
			if ok && prefix != "" {
				msg = prefix
			}
		}
		if msg != "" {
			_, _ = io.WriteString(w, "\n")
			writeIndent(w, _errsIndent, errsDepth, "cause: "+msg)
		}

	default:
		writeIndent(w, _errsIndent, errsDepth, terr.Error())
	}
}

func filterNonNil(errs []error) []error {
	hasNil := false
	for _, e := range errs {
		if e == nil {
			hasNil = true
			break
		}
	}
	if !hasNil {
		return errs
	}
	out := make([]error, 0, len(errs))
	for _, e := range errs {
		if e != nil {
			out = append(out, e)
		}
	}
	return out
}

func isPlainJoinErr(err error, children []error) bool {
	msg := err.Error()
	for i, child := range children {
		if i > 0 {
			if len(msg) == 0 || msg[0] != '\n' {
				return false
			}
			msg = msg[1:]
		}
		cmsg := child.Error()
		if !strings.HasPrefix(msg, cmsg) {
			return false
		}
		msg = msg[len(cmsg):]
	}
	return len(msg) == 0
}

func PanicToErr(p any) error {
	return panicToErr(p, "panic", 1)
}

func PanicToErrWithMsg(p any, msg string) error {
	return panicToErr(p, msg, 1)
}

func panicToErr(p any, msg string, extraSkip int) error {
	if p == nil {
		return nil
	}
	switch pt := p.(type) {
	case error:
		if msg == "" {
			return WithStackSkip(pt, extraSkip+1)
		}
		return WrapSkip(pt, extraSkip+1, msg)
	default:
		var text string
		if msg == "" {
			text = fmt.Sprintf("%+v", p)
		} else {
			text = fmt.Sprintf("%s: %+v", msg, p)
		}
		return &fundamental{
			msg:   text,
			stack: callers(3 + extraSkip),
		}
	}
}
