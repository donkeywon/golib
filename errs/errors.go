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
	"strings"
)

// New returns an error with the supplied message.
// New also records the stack trace at the point it was called.
func New(message string) error {
	return &fundamental{
		msg:   message,
		stack: callers(3),
	}
}

// Errorf formats according to a format specifier and returns the string
// as a value that satisfies error. If the format specifier includes a %w verb,
// the returned error wraps the operand(s) and preserves Unwrap semantics.
// Errorf also records the stack trace at the point it was called.
func Errorf(format string, args ...any) error {
	if !strings.ContainsRune(format, 'w') {
		return &fundamental{
			msg:   fmt.Sprintf(format, args...),
			stack: callers(3),
		}
	}

	err := fmt.Errorf(format, args...)
	switch err.(type) {
	case wrappedErr, wrappedErrs:
		s := callers(3)
		return &withStack{error: err, stack: s, foldAt: deduplicateWithStackErr(err, s)}
	default:
		return &fundamental{msg: err.Error(), stack: callers(3)}
	}
}

// fundamental is an error that has a message and a stack, but no cause.
type fundamental struct {
	stack
	msg string
}

func (f *fundamental) Error() string { return f.msg }

func (f *fundamental) Format(s fmt.State, verb rune) {
	switch verb {
	case 'v':
		if s.Flag('+') {
			_, _ = io.WriteString(s, f.msg)
			f.stack.Format(s, verb)
			return
		}
		fallthrough
	case 's':
		_, _ = io.WriteString(s, f.msg)
	case 'q':
		_, _ = fmt.Fprintf(s, "%q", f.msg)
	}
}

// WithStack annotates err with a stack trace at the point WithStack was called.
// If err is nil, WithStack returns nil.
func WithStack(err error) error {
	return WithStackSkip(err, 1)
}

// WithStackSkip annotates err with a stack trace skipping extra caller frames.
// If err is nil, WithStackSkip returns nil.
func WithStackSkip(err error, skip int) error {
	if err == nil {
		return nil
	}
	s := callers(3 + max(skip, 0))
	return &withStack{
		error:  err,
		stack:  s,
		foldAt: deduplicateWithStackErr(err, s),
	}
}

type withStack struct {
	error
	stack
	foldAt int
}

// Unwrap provides compatibility for Go 1.13 error chains.
func (w *withStack) Unwrap() error { return w.error }

func (w *withStack) Format(s fmt.State, verb rune) {
	switch verb {
	case 'v':
		if s.Flag('+') {
			ErrToStack(w, s, 0)
			return
		}
		fallthrough
	case 's':
		_, _ = io.WriteString(s, w.Error())
	case 'q':
		_, _ = fmt.Fprintf(s, "%q", w.Error())
	}
}

// Wrap returns an error annotating err with a stack trace
// at the point Wrap is called, and the supplied message.
// If err is nil, Wrap returns nil.
func Wrap(err error, message string) error {
	return WrapSkip(err, 1, message)
}

// WrapSkip is like Wrap but skips extra caller frames.
func WrapSkip(err error, skip int, message string) error {
	if err == nil {
		return nil
	}
	if message != "" {
		err = &withMessage{
			cause: err,
			msg:   message,
		}
	}
	s := callers(3 + max(skip, 0))
	return &withStack{
		error:  err,
		stack:  s,
		foldAt: deduplicateWithStackErr(err, s),
	}
}

// Wrapf returns an error annotating err with a stack trace
// at the point Wrapf is called, and the format specifier.
// If err is nil, Wrapf returns nil.
func Wrapf(err error, format string, args ...any) error {
	return WrapfSkip(err, 1, format, args...)
}

// WrapfSkip is like Wrapf but skips extra caller frames.
func WrapfSkip(err error, skip int, format string, args ...any) error {
	if err == nil {
		return nil
	}
	if msg := fmt.Sprintf(format, args...); msg != "" {
		err = &withMessage{
			cause: err,
			msg:   msg,
		}
	}
	s := callers(3 + max(skip, 0))
	return &withStack{
		error:  err,
		stack:  s,
		foldAt: deduplicateWithStackErr(err, s),
	}
}

// WithMessage annotates err with a new message.
// If err is nil, WithMessage returns nil.
func WithMessage(err error, message string) error {
	if err == nil || message == "" {
		return err
	}
	return &withMessage{
		cause: err,
		msg:   message,
	}
}

// WithMessagef annotates err with the format specifier.
// If err is nil, WithMessagef returns nil.
func WithMessagef(err error, format string, args ...any) error {
	if err == nil {
		return nil
	}
	msg := fmt.Sprintf(format, args...)
	if msg == "" {
		return err
	}
	return &withMessage{
		cause: err,
		msg:   msg,
	}
}

type withMessage struct {
	cause error
	msg   string
}

func (w *withMessage) Error() string {
	if w.msg == "" {
		return w.cause.Error()
	}
	return w.msg + ": " + w.cause.Error()
}

// Unwrap provides compatibility for Go 1.13 error chains.
func (w *withMessage) Unwrap() error { return w.cause }

func (w *withMessage) Format(s fmt.State, verb rune) {
	switch verb {
	case 'v':
		if s.Flag('+') {
			ErrToStack(w, s, 0)
			return
		}
		fallthrough
	case 's':
		_, _ = io.WriteString(s, w.Error())
	case 'q':
		_, _ = fmt.Fprintf(s, "%q", w.Error())
	}
}
