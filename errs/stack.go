// Copyright (c) 2015, Dave Cheney <dave@cheney.net>
// All rights reserved.

// Redistribution and use in source and binary forms, with or without
// modification, are permitted provided that the following conditions are met:

// * Redistributions of source code must retain the above copyright notice, this
//   list of conditions and the following disclaimer.

// * Redistributions in binary form must reproduce the above copyright notice,
//   this list of conditions and the following disclaimer in the documentation
//   and/or other materials provided with the distribution.

// THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS "AS IS"
// AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT LIMITED TO, THE
// IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR A PARTICULAR PURPOSE ARE
// DISCLAIMED. IN NO EVENT SHALL THE COPYRIGHT HOLDER OR CONTRIBUTORS BE LIABLE
// FOR ANY DIRECT, INDIRECT, INCIDENTAL, SPECIAL, EXEMPLARY, OR CONSEQUENTIAL
// DAMAGES (INCLUDING, BUT NOT LIMITED TO, PROCUREMENT OF SUBSTITUTE GOODS OR
// SERVICES; LOSS OF USE, DATA, OR PROFITS; OR BUSINESS INTERRUPTION) HOWEVER
// CAUSED AND ON ANY THEORY OF LIABILITY, WHETHER IN CONTRACT, STRICT LIABILITY,
// OR TORT (INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY OUT OF THE USE
// OF THIS SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF SUCH DAMAGE.

// Copied from github.com/pkg/errors and modified

package errs

import (
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

const maxStackDepth = 64

// Frame represents a program counter inside a stack frame.
// For historical reasons if Frame is interpreted as a uintptr
// its value represents the program counter + 1.
type Frame uintptr

func (f Frame) resolve() runtime.Frame {
	if f == 0 {
		return runtime.Frame{}
	}
	var pcs [1]uintptr
	pcs[0] = uintptr(f)
	frame, _ := runtime.CallersFrames(pcs[:]).Next()
	return frame
}

func frameName(f runtime.Frame) string {
	if f.Function == "" {
		return "unknown"
	}
	return f.Function
}

func frameFile(f runtime.Frame) string {
	if f.File == "" {
		return "unknown"
	}
	return f.File
}

func writeFrameVerbose(w io.Writer, frame runtime.Frame, lineBuf []byte) {
	_, _ = io.WriteString(w, "\t")
	_, _ = io.WriteString(w, frameName(frame))
	_, _ = io.WriteString(w, "(")
	_, _ = io.WriteString(w, filepath.Base(frameFile(frame)))
	_, _ = io.WriteString(w, ":")
	_, _ = w.Write(strconv.AppendInt(lineBuf, int64(frame.Line), 10))
	_, _ = io.WriteString(w, ")")
}

// Format formats the frame according to the fmt.Formatter interface.
//
//	%s    source file
//	%d    source line
//	%n    function name
//	%v    equivalent to %s:%d
//
// Format accepts flags that alter the printing of some verbs, as follows:
//
//	%+s   function name and path of source file separated by \n\t (<funcname>\n\t<path>)
//	%+v   \t<funcname>(<basename>:<line>)
func (f Frame) Format(s fmt.State, verb rune) {
	frame := f.resolve()
	switch verb {
	case 's':
		if s.Flag('+') {
			_, _ = io.WriteString(s, frameName(frame))
			_, _ = io.WriteString(s, "\n\t")
			_, _ = io.WriteString(s, frameFile(frame))
		} else {
			_, _ = io.WriteString(s, filepath.Base(frameFile(frame)))
		}
	case 'd':
		var buf [20]byte
		_, _ = s.Write(strconv.AppendInt(buf[:0], int64(frame.Line), 10))
	case 'n':
		_, _ = io.WriteString(s, funcname(frameName(frame)))
	case 'v':
		var buf [20]byte
		if s.Flag('+') {
			writeFrameVerbose(s, frame, buf[:0])
			return
		}
		_, _ = io.WriteString(s, filepath.Base(frameFile(frame)))
		_, _ = io.WriteString(s, ":")
		_, _ = s.Write(strconv.AppendInt(buf[:0], int64(frame.Line), 10))
	}
}

// MarshalText formats a stacktrace Frame as a text string.
func (f Frame) MarshalText() ([]byte, error) {
	frame := f.resolve()
	name := frameName(frame)
	if name == "unknown" {
		return []byte(name), nil
	}
	var buf []byte
	buf = append(buf, name...)
	buf = append(buf, ' ')
	buf = append(buf, frameFile(frame)...)
	buf = append(buf, ':')
	buf = strconv.AppendInt(buf, int64(frame.Line), 10)
	return buf, nil
}

// StackTrace is stack of Frames from innermost (newest) to outermost (oldest).
type StackTrace []Frame

// Format formats the stack of Frames according to the fmt.Formatter interface.
//
//	%s	lists source files for each Frame in the stack
//	%v	lists the source file and line number for each Frame in the stack
//
// Format accepts flags that alter the printing of some verbs, as follows:
//
//	%+v   Prints filename, function, and line number for each Frame in the stack.
func (st StackTrace) Format(s fmt.State, verb rune) {
	switch verb {
	case 'v':
		switch {
		case s.Flag('+'):
			for _, f := range st {
				_, _ = io.WriteString(s, "\n")
				f.Format(s, verb)
			}
		case s.Flag('#'):
			_, _ = fmt.Fprintf(s, "%#v", []Frame(st))
		default:
			st.formatSlice(s, verb)
		}
	case 's':
		st.formatSlice(s, verb)
	}
}

// formatSlice will format this StackTrace into the given buffer as a slice of
// Frame, only valid when called with '%s' or '%v'.
func (st StackTrace) formatSlice(s fmt.State, verb rune) {
	_, _ = io.WriteString(s, "[")
	for i, f := range st {
		if i > 0 {
			_, _ = io.WriteString(s, " ")
		}
		f.Format(s, verb)
	}
	_, _ = io.WriteString(s, "]")
}

// stack represents a stack of program counters.
type stack []uintptr

func (s stack) Format(st fmt.State, verb rune) {
	if verb == 'v' && st.Flag('+') {
		s.formatWithIndent(st, "", 0)
	}
}

func (s stack) formatWithIndent(w io.Writer, indent string, indentCount int) {
	if len(s) == 0 {
		return
	}
	var lineBuf [20]byte
	frames := runtime.CallersFrames(s)
	for {
		frame, more := frames.Next()
		_, _ = io.WriteString(w, "\n")
		for range indentCount {
			_, _ = io.WriteString(w, indent)
		}
		writeFrameVerbose(w, frame, lineBuf[:0])
		if !more {
			break
		}
	}
}

func (s stack) Stack() []uintptr {
	return s
}

func (s stack) StackTrace() StackTrace {
	f := make([]Frame, len(s))
	for i, pc := range s {
		f[i] = Frame(pc)
	}
	return f
}

func callers(skip int) stack {
	var pcs [maxStackDepth]uintptr
	n := runtime.Callers(skip, pcs[:])
	st := make(stack, n)
	copy(st, pcs[:n])
	return st
}

// funcname removes the package path prefix from a function name reported by runtime.Frame.Function,
// handling generic type parameters that may themselves contain slashes and dots.
func funcname(name string) string {
	prefix := name
	if i := strings.IndexByte(prefix, '['); i >= 0 {
		prefix = prefix[:i]
	}
	if i := strings.LastIndexByte(prefix, '/'); i >= 0 {
		name = name[i+1:]
		prefix = prefix[i+1:]
	}
	if i := strings.IndexByte(prefix, '.'); i >= 0 {
		name = name[i+1:]
	}
	return name
}

func deduplicateWithStackErr(err error, s stack) int {
	return deduplicateWithStackErrDepth(err, s, 0)
}

func deduplicateWithStackErrDepth(err error, s stack, depth int) int {
	if err == nil || len(s) == 0 || depth >= maxErrDepth {
		return len(s)
	}
	switch terr := err.(type) {
	case wrappedErrs, anotherWrappedErrs:
		minIdx := len(s)
		if st, ok := terr.(stackTracer); ok {
			minIdx = min(minIdx, deduplicateWithStackTracer(st, s))
			if minIdx == 0 {
				return 0
			}
		}
		var errs []error
		if tterr, ok := terr.(wrappedErrs); ok {
			errs = tterr.Unwrap()
		} else {
			errs = terr.(anotherWrappedErrs).WrappedErrors()
		}
		for _, e := range errs {
			if e == nil {
				continue
			}
			minIdx = min(minIdx, deduplicateWithStackErrDepth(e, s, depth+1))
			if minIdx == 0 {
				return 0
			}
		}
		return minIdx
	case wrappedErr:
		minIdx := len(s)
		if st, ok := terr.(stackTracer); ok {
			minIdx = min(minIdx, deduplicateWithStackTracer(st, s))
			if minIdx == 0 {
				return 0
			}
		}
		return min(minIdx, deduplicateWithStackErrDepth(terr.Unwrap(), s, depth+1))
	case stackTracer:
		return deduplicateWithStackTracer(terr, s)
	}
	return len(s)
}

func deduplicateWithStackTracer(err stackTracer, s stack) int {
	errSt := err.Stack()
	if len(errSt) == 0 || len(s) == 0 {
		return len(s)
	}

	i, j := len(errSt)-1, len(s)-1
	if errSt[i] != s[j] {
		// Only scan upward when errSt was truncated at maxStackDepth.
		if len(errSt) < maxStackDepth {
			return len(s)
		}
		found := false
		for k := j - 1; k >= 0; k-- {
			if s[k] == errSt[i] {
				j = k
				found = true
				break
			}
		}
		if !found {
			return len(s)
		}
	}

	for i >= 0 && j >= 0 && errSt[i] == s[j] {
		i--
		j--
	}
	return j + 1
}
