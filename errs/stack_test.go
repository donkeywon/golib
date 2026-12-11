package errs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// ── doubles ──

// plainErr is a trivial error: no Unwrap, no Format.
type plainErr struct{ msg string }

func (e plainErr) Error() string { return e.msg }

// wrapErr implements wrappedErr (Unwrap() error).
type wrapErr struct {
	msg   string
	inner error
}

func (e wrapErr) Error() string { return e.msg }
func (e wrapErr) Unwrap() error { return e.inner }

// multiErr implements wrappedErrs (Unwrap() []error), like errors.Join.
type multiErr []error

func (m multiErr) Error() string {
	msgs := make([]string, 0, len(m))
	for _, e := range m {
		if e == nil {
			continue // matches errors.Join: nil children are skipped
		}
		msgs = append(msgs, e.Error())
	}
	return strings.Join(msgs, "\n")
}

func (m multiErr) Unwrap() []error { return m }

// foreignMulti implements anotherWrappedErrs (WrappedErrors() []error).
type foreignMulti []error

func (f foreignMulti) Error() string {
	msgs := make([]string, 0, len(f))
	for _, e := range f {
		if e == nil {
			continue
		}
		msgs = append(msgs, e.Error())
	}
	return strings.Join(msgs, "; ")
}

func (f foreignMulti) WrappedErrors() []error { return f }

// plainTracer exposes only Stack().
type plainTracer struct {
	msg string
	st  stack
}

func (p plainTracer) Error() string    { return p.msg }
func (p plainTracer) Stack() []uintptr { return p.st }

// wrapTracer exposes Stack() and Unwrap().
type wrapTracer struct {
	msg   string
	st    stack
	inner error
}

func (w wrapTracer) Error() string    { return w.msg }
func (w wrapTracer) Stack() []uintptr { return w.st }
func (w wrapTracer) Unwrap() error    { return w.inner }

// multiTracer exposes Stack() and Unwrap() []error.
type multiTracer struct {
	msg   string
	st    stack
	inner []error
}

func (m multiTracer) Error() string    { return m.msg }
func (m multiTracer) Stack() []uintptr { return m.st }
func (m multiTracer) Unwrap() []error  { return m.inner }

// allNilMulti reports a message but has no non-nil children.
type allNilMulti struct{}

func (allNilMulti) Error() string   { return "all nil" }
func (allNilMulti) Unwrap() []error { return []error{nil, nil} }

// plainFormatter implements fmt.Formatter only.
type plainFormatter struct{ msg string }

func (f plainFormatter) Error() string { return f.msg }
func (f plainFormatter) Format(s fmt.State, _ rune) {
	_, _ = io.WriteString(s, "formatted:"+f.msg)
}

// noStack builds an errs error without a stack so the output is deterministic.
func noStack(msg string) *fundamental { return &fundamental{msg: msg} }

// ── New / Errorf ──

func TestNew(t *testing.T) {
	tests := []struct {
		name string
		msg  string
	}{
		{name: "plain", msg: "boom"},
		{name: "format verbs are not expanded", msg: "100%"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := New(tt.msg)

			require.Equal(t, tt.msg, err.Error())
			require.NotEmpty(t, err.(*fundamental).stack, "New must capture a stack")
			require.Contains(t, ErrToStackString(err), tt.msg)
		})
	}
}

func TestErrorf(t *testing.T) {
	base := errors.New("base")

	tests := []struct {
		name      string
		format    string
		args      []any
		wantMsg   string
		wantWrap  error
		wantStack bool
	}{
		{name: "no verbs", format: "static", wantMsg: "static", wantStack: true},
		{name: "with args", format: "open %s failed", args: []any{"db"}, wantMsg: "open db failed", wantStack: true},
		{
			name:     "with %w wraps",
			format:   "open: %w",
			args:     []any{base},
			wantMsg:  "open: base",
			wantWrap: base,
		},
		{
			name:    "w inside a literal word takes the slow path",
			format:  "wow %s",
			args:    []any{"x"},
			wantMsg: "wow x",
		},
		{
			name:    "%w with a nil operand is not wrappable",
			format:  "%w",
			args:    []any{nil},
			wantMsg: "%!w(<nil>)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Errorf(tt.format, tt.args...)

			require.Equal(t, tt.wantMsg, err.Error())
			if tt.wantWrap != nil {
				require.ErrorIs(t, err, tt.wantWrap)
			}
			if tt.wantStack {
				require.Contains(t, ErrToStackString(err), "stack_test.go")
			}
		})
	}
}

// ── Format verbs ──

func TestErrorFormatVerbs(t *testing.T) {
	tests := []struct {
		name   string
		err    error
		verb   string
		want   string
		prefix bool
	}{
		// fundamental
		{name: "fundamental %s", err: noStack("boom"), verb: "%s", want: "boom"},
		{name: "fundamental %v", err: noStack("boom"), verb: "%v", want: "boom"},
		{name: "fundamental %q", err: noStack("boom"), verb: "%q", want: `"boom"`},
		// withMessage
		{name: "withMessage %v", err: &withMessage{cause: noStack("inner"), msg: "ctx"}, verb: "%v", want: "ctx: inner"},
		{name: "withMessage %s", err: &withMessage{cause: noStack("inner"), msg: "ctx"}, verb: "%s", want: "ctx: inner"},
		{name: "withMessage %q", err: &withMessage{cause: noStack("inner"), msg: "ctx"}, verb: "%q", want: `"ctx: inner"`},
		{name: "withMessage empty %s", err: &withMessage{cause: noStack("inner")}, verb: "%s", want: "inner"},
		// %+v 走带栈分支（后面跟栈帧，只比对前缀）
		{name: "fundamental %+v", err: New("root"), verb: "%+v", want: "root", prefix: true},
		{name: "withStack %+v", err: Wrap(errors.New("inner"), "ctx"), verb: "%+v", want: "inner\ncause: ctx", prefix: true},
		{name: "withMessage %+v", err: &withMessage{cause: noStack("inner"), msg: "ctx"}, verb: "%+v", want: "inner\ncause: ctx", prefix: true},
		// withStack
		{name: "withStack %v", err: &withStack{error: noStack("inner")}, verb: "%v", want: "inner"},
		{name: "withStack %s", err: &withStack{error: noStack("inner")}, verb: "%s", want: "inner"},
		{name: "withStack %q", err: &withStack{error: noStack("inner")}, verb: "%q", want: `"inner"`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := fmt.Sprintf(tt.verb, tt.err)
			if tt.prefix {
				require.True(t, strings.HasPrefix(got, tt.want), "got %q, want prefix %q", got, tt.want)
				return
			}
			require.Equal(t, tt.want, got)
		})
	}
}

// ── Wrap family ──

func TestWrap(t *testing.T) {
	base := errors.New("base")

	tests := []struct {
		name    string
		fn      func() error
		wantNil bool
		wantMsg string
	}{
		{name: "Wrap(nil)", fn: func() error { return Wrap(nil, "ctx") }, wantNil: true},
		{name: "Wrap ok", fn: func() error { return Wrap(base, "ctx") }, wantMsg: "ctx: base"},
		{name: "Wrap empty message", fn: func() error { return Wrap(base, "") }, wantMsg: "base"},
		{name: "WrapSkip", fn: func() error { return WrapSkip(base, 0, "ctx") }, wantMsg: "ctx: base"},
		{name: "WrapSkip negative skip", fn: func() error { return WrapSkip(base, -5, "ctx") }, wantMsg: "ctx: base"},
		{name: "Wrapf(nil)", fn: func() error { return Wrapf(nil, "ctx") }, wantNil: true},
		{name: "Wrapf ok", fn: func() error { return Wrapf(base, "ctx %d", 1) }, wantMsg: "ctx 1: base"},
		{name: "Wrapf empty result", fn: func() error { return Wrapf(base, "%s", "") }, wantMsg: "base"},
		{name: "WrapfSkip", fn: func() error { return WrapfSkip(base, 2, "ctx %d", 2) }, wantMsg: "ctx 2: base"},
		{name: "WithStack(nil)", fn: func() error { return WithStack(nil) }, wantNil: true},
		{name: "WithStack ok", fn: func() error { return WithStack(base) }, wantMsg: "base"},
		{name: "WithStackSkip", fn: func() error { return WithStackSkip(base, 2) }, wantMsg: "base"},
		{name: "WithMessage(nil)", fn: func() error { return WithMessage(nil, "ctx") }, wantNil: true},
		{name: "WithMessage ok", fn: func() error { return WithMessage(base, "ctx") }, wantMsg: "ctx: base"},
		{name: "WithMessage empty", fn: func() error { return WithMessage(base, "") }, wantMsg: "base"},
		{name: "WithMessagef(nil)", fn: func() error { return WithMessagef(nil, "ctx") }, wantNil: true},
		{name: "WithMessagef ok", fn: func() error { return WithMessagef(base, "ctx %d", 3) }, wantMsg: "ctx 3: base"},
		{name: "WithMessagef empty", fn: func() error { return WithMessagef(base, "%s", "") }, wantMsg: "base"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.fn()
			if tt.wantNil {
				require.Nil(t, err)
				return
			}
			require.NotNil(t, err)
			require.Equal(t, tt.wantMsg, err.Error())
		})
	}
}

// TestWrapStackTopFrame checks the recorded stack starts at the caller, not inside errs.
func TestWrapStackTopFrame(t *testing.T) {
	tests := []struct {
		name string
		fn   func() error
	}{
		{name: "New", fn: func() error { return New("x") }},
		{name: "Errorf", fn: func() error { return Errorf("x %d", 1) }},
		{name: "Wrap", fn: func() error { return Wrap(errors.New("b"), "x") }},
		{name: "WrapSkip", fn: func() error { return WrapSkip(errors.New("b"), 1, "x") }},
		{name: "WithStack", fn: func() error { return WithStack(errors.New("b")) }},
		{name: "PanicToErr", fn: func() error { return PanicToErr(errors.New("b")) }},
		{name: "PanicToErrWithMsg", fn: func() error { return PanicToErrWithMsg(errors.New("b"), "m") }},
		{name: "PanicToErrWithMsg empty", fn: func() error { return PanicToErrWithMsg(errors.New("b"), "") }},
		{name: "PanicToErr non-error", fn: func() error { return PanicToErr("v") }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.fn()

			out := ErrToStackString(err)
			require.Contains(t, out, "TestWrapStackTopFrame")

			// the first frame must be this test's closure, not an errs helper
			var first string
			for _, line := range strings.Split(out, "\n") {
				if strings.HasPrefix(line, "\t") {
					first = line
					break
				}
			}
			require.Contains(t, first, "TestWrapStackTopFrame")
			require.NotContains(t, first, "errs.PanicToErr")
			require.NotContains(t, first, "errs.Wrap")
		})
	}
}

// ── Frame / StackTrace ──

func TestFrameFormat(t *testing.T) {
	pcs := make([]uintptr, 1)
	n := runtime.Callers(1, pcs) // skip Callers itself so the frame is this test
	require.Positive(t, n)
	f := Frame(pcs[0])

	zero := Frame(0)

	tests := []struct {
		name string
		f    Frame
		verb string
		want string
	}{
		{name: "s", f: f, verb: "%s", want: "stack_test.go"},
		{name: "s zero", f: zero, verb: "%s", want: "unknown"},
		{name: "d", f: f, verb: "%d", want: ""},
		{name: "n", f: f, verb: "%n", want: "TestFrameFormat"},
		{name: "v", f: f, verb: "%v", want: "stack_test.go:"},
		{name: "plus s", f: f, verb: "%+s", want: "TestFrameFormat"},
		{name: "plus v", f: f, verb: "%+v", want: "(stack_test.go:"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := fmt.Sprintf(tt.verb, tt.f)
			if tt.want == "" {
				require.NotEmpty(t, got)
				return
			}
			require.Contains(t, got, tt.want)
		})
	}
}

func TestFrameZero(t *testing.T) {
	require.Equal(t, "unknown", fmt.Sprintf("%s", Frame(0)))
	require.Contains(t, fmt.Sprintf("%d", Frame(0)), "0")
	require.Contains(t, fmt.Sprintf("%n", Frame(0)), "unknown")
}

func TestFrameMarshalText(t *testing.T) {
	t.Run("unknown", func(t *testing.T) {
		data, err := Frame(0).MarshalText()
		require.NoError(t, err)
		require.Equal(t, "unknown", string(data))
	})

	t.Run("known", func(t *testing.T) {
		pcs := make([]uintptr, 1)
		runtime.Callers(1, pcs)

		data, err := Frame(pcs[0]).MarshalText()

		require.NoError(t, err)
		require.Contains(t, string(data), "stack_test.go")
	})
}

func TestStackTrace(t *testing.T) {
	pcs := make([]uintptr, 2)
	n := runtime.Callers(1, pcs)
	require.Positive(t, n)
	st := (stack)(pcs[:n]).StackTrace()

	tests := []struct {
		name    string
		verb    string
		wantSub string
	}{
		{name: "s", verb: "%s", wantSub: "["},
		{name: "v", verb: "%v", wantSub: "stack_test.go"},
		{name: "plus v", verb: "%+v", wantSub: "\n\t"},
		{name: "hash v", verb: "%#v", wantSub: "errs.Frame"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Contains(t, fmt.Sprintf(tt.verb, st), tt.wantSub)
		})
	}

	require.Len(t, st, n)
}

func TestStackHelpers(t *testing.T) {
	s := callers(1)
	require.NotEmpty(t, s)
	require.Equal(t, []uintptr(s), s.Stack())
	require.Len(t, s.StackTrace(), len(s))
}

func TestFuncname(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "plain", in: "main.foo", want: "foo"},
		{name: "with package path", in: "example.com/pkg.Foo", want: "Foo"},
		{name: "method", in: "example.com/pkg.(*T).Method", want: "(*T).Method"},
		{name: "generic with slash in type param", in: "example.com/pkg.F[example.com/x.Y]", want: "F[example.com/x.Y]"},
		{name: "generic method", in: "example.com/pkg.(*T[go.shape.string]).M", want: "(*T[go.shape.string]).M"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, funcname(tt.in))
		})
	}
}

// ── dedup ──

func TestDeduplicateWithStackErr(t *testing.T) {
	st := stack{100, 200, 300}

	tests := []struct {
		name string
		err  error
		s    stack
		want int
	}{
		{name: "nil error", err: nil, s: st, want: len(st)},
		{name: "empty stack", err: plainErr{msg: "x"}, s: nil, want: 0},
		{name: "plain error has no stack", err: plainErr{msg: "x"}, s: st, want: len(st)},
		{
			name: "stack tracer matches at frame 1",
			err:  plainTracer{st: stack{200, 300}},
			s:    st,
			want: 1,
		},
		{
			name: "stack tracer matches at frame 0",
			err:  plainTracer{st: stack{100, 200, 300}},
			s:    st,
			want: 0,
		},
		{
			name: "wrapped err with tracer",
			err:  wrapErr{inner: plainTracer{st: stack{300}}},
			s:    st,
			want: 2,
		},
		{
			name: "wrapped err without tracer",
			err:  wrapErr{inner: plainErr{msg: "x"}},
			s:    st,
			want: len(st),
		},
		{
			name: "multi err with tracer",
			err:  multiErr{plainErr{msg: "a"}, plainTracer{st: stack{200, 300}}},
			s:    st,
			want: 1,
		},
		{
			name: "multi err child hits zero",
			err:  multiErr{plainErr{msg: "a"}, plainTracer{st: stack{100, 200, 300}}},
			s:    st,
			want: 0,
		},
		{
			name: "multi err with nil child",
			err:  multiErr{nil, plainTracer{st: stack{300}}},
			s:    st,
			want: 2,
		},
		{
			name: "foreign multi err with tracer",
			err:  foreignMulti{plainErr{msg: "a"}, plainTracer{st: stack{300}}},
			s:    st,
			want: 2,
		},
		{
			name: "wrapping tracer stops at zero",
			err:  wrapTracer{st: stack{100, 200, 300}, inner: plainErr{msg: "x"}},
			s:    st,
			want: 0,
		},
		{
			name: "multi tracer stops at zero",
			err:  multiTracer{st: stack{100, 200, 300}, inner: []error{plainErr{msg: "x"}}},
			s:    st,
			want: 0,
		},
		{
			name: "multi tracer without zero",
			err:  multiTracer{st: stack{300}, inner: []error{plainErr{msg: "x"}}},
			s:    st,
			want: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, deduplicateWithStackErr(tt.err, tt.s))
		})
	}
}

func TestDeduplicateDepthGuard(t *testing.T) {
	require.Equal(t, 3, deduplicateWithStackErrDepth(plainErr{msg: "x"}, stack{1, 2, 3}, maxErrDepth))
}

func TestDeduplicateWithStackTracer(t *testing.T) {
	long := make(stack, maxStackDepth)
	for i := range long {
		long[i] = uintptr(1000 + i)
	}

	tests := []struct {
		name string
		err  stackTracer
		s    stack
		want int
	}{
		{name: "empty err stack", err: plainTracer{}, s: stack{1, 2}, want: 2},
		{name: "empty new stack", err: plainTracer{st: stack{1}}, s: nil, want: 0},
		{name: "common suffix", err: plainTracer{st: stack{2, 3}}, s: stack{1, 2, 3}, want: 1},
		{name: "no suffix and short stack", err: plainTracer{st: stack{9}}, s: stack{1, 2, 3}, want: 3},
		{
			name: "truncated err stack is searched upward",
			err:  plainTracer{st: long},
			s:    stack{long[len(long)-1], 1, 2},
			want: 0,
		},
		{
			name: "truncated err stack not found",
			err:  plainTracer{st: long},
			s:    stack{1, 2, 3},
			want: 3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, deduplicateWithStackTracer(tt.err, tt.s))
		})
	}
}

// ── ErrToStackString shapes ──

func TestErrToStackString(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "nil", err: nil, want: ""},
		{name: "fundamental", err: noStack("root"), want: "root"},
		{
			name: "with message",
			err:  &withMessage{cause: noStack("root"), msg: "ctx"},
			want: "root\ncause: ctx",
		},
		{
			name: "with message without cause",
			err:  &withMessage{msg: "ctx"},
			want: "cause: ctx",
		},
		{
			name: "with message without text",
			err:  &withMessage{cause: noStack("root")},
			want: "root",
		},
		{
			name: "with stack of empty stack keeps the message",
			err:  &withStack{error: noStack("root")},
			want: "root",
		},

		{
			name: "join of two",
			err:  multiErr{noStack("a"), noStack("b")},
			want: "multi error occurred:\n  - a\n  - b",
		},
		{
			name: "join of one unwraps",
			err:  multiErr{noStack("a")},
			want: "a",
		},
		{
			name: "join of nils prints nothing",
			err:  multiErr{nil, nil},
			want: "",
		},
		{
			name: "multi with only nil children keeps its message",
			err:  allNilMulti{},
			want: "all nil",
		},
		{
			name: "foreign multi always uses the generic header",
			err:  foreignMulti{noStack("a"), noStack("b")},
			want: "multi error occurred:\n  - a\n  - b",
		},
		{
			name: "plain formatter",
			err:  plainFormatter{msg: "p"},
			want: "formatted:p",
		},
		{
			name: "wrapped error with nil cause",
			err:  wrapErr{msg: "only"},
			want: "only",
		},
		{
			name: "wrapped error keeps distinct message",
			err:  wrapErr{msg: "ctx: inner", inner: noStack("inner")},
			want: "inner\ncause: ctx",
		},
		{
			name: "wrapped error with identical message",
			err:  wrapErr{msg: "inner", inner: noStack("inner")},
			want: "inner",
		},
		{
			name: "wrapped error without colon separator",
			err:  wrapErr{msg: "ctx inner", inner: noStack("inner")},
			want: "inner\ncause: ctx inner",
		},
		{
			name: "plain error",
			err:  plainErr{msg: "plain"},
			want: "plain",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, ErrToStackString(tt.err))
		})
	}
}

func TestWithStackFoldOutput(t *testing.T) {
	st := callers(1)
	require.GreaterOrEqual(t, len(st), 2)

	tests := []struct {
		name       string
		foldAt     int
		wantMore   bool
		wantFrames int
	}{
		{name: "zero foldAt still prints one frame", foldAt: 0, wantMore: true, wantFrames: 1},
		{name: "negative foldAt is clamped", foldAt: -3, wantMore: true, wantFrames: 1},
		{name: "full foldAt hides nothing", foldAt: len(st), wantMore: false, wantFrames: len(st)},
		{name: "beyond length is clamped", foldAt: len(st) + 5, wantMore: false, wantFrames: len(st)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := ErrToStackString(&withStack{error: noStack("root"), stack: st, foldAt: tt.foldAt})

			require.Contains(t, out, "root")
			require.Equal(t, tt.wantMore, strings.Contains(out, "... "))

			frames := 0
			for line := range strings.Lines(out) {
				if strings.HasPrefix(line, "\t") && !strings.Contains(line, "... ") {
					frames++
				}
			}
			require.Equal(t, tt.wantFrames, frames)
		})
	}
}

func TestErrToStackWithIndent(t *testing.T) {
	var buf bytes.Buffer
	ErrToStack(Wrap(errors.New("inner"), "ctx"), &buf, 2)

	out := buf.String()
	require.Contains(t, out, "inner")
	require.Contains(t, out, "    ", "frames must be indented when errsDepth > 0")
}

func TestErrToStackStackWithoutError(t *testing.T) {
	out := ErrToStackString(&withStack{stack: stack{0}})
	require.True(t, strings.HasPrefix(out, "\n\t"), "output starts with the frame separator: %q", out)
	require.Contains(t, out, "unknown")
}

func TestErrToStackFormatErrHeader(t *testing.T) {
	// fmt.Errorf with several %w keeps its own header instead of the generic one
	err := fmt.Errorf("batch: %w; %w", noStack("a"), noStack("b"))

	require.Equal(t, "batch: a; b\n  - a\n  - b", ErrToStackString(err))
}

func TestErrToStackDepthGuard(t *testing.T) {
	// a chain deeper than maxErrDepth must stop instead of recursing forever
	var err error = noStack("deep")
	for i := 0; i < maxErrDepth+5; i++ {
		err = &withMessage{cause: err, msg: fmt.Sprintf("l%d", i)}
	}

	out := ErrToStackString(err)
	require.Contains(t, out, "l4: l3: l2: l1: l0: deep", "深度保护截断点必须存在")
	require.Contains(t, out, "cause: l5")
	require.NotContains(t, out, "cause: l4\n", "截断后不得继续深入内层")
	require.NotContains(t, out, "cause: l0\n")
}

func TestErrToStackIntoWriter(t *testing.T) {
	var buf bytes.Buffer
	ErrToStack(nil, &buf, 0)
	require.Empty(t, buf.String())

	ErrToStack(noStack("x"), &buf, 0)
	require.Equal(t, "x", buf.String())
}

// ── writeIndent / helpers ──

func TestWriteIndent(t *testing.T) {
	tests := []struct {
		name   string
		indent string
		count  int
		in     string
		want   string
	}{
		{name: "no indent", indent: "  ", count: 0, in: "a\nb", want: "a\nb"},
		{name: "single line", indent: "  ", count: 1, in: "a", want: "  a"},
		{name: "multi line", indent: "  ", count: 1, in: "a\nb", want: "  a\n  b"},
		{name: "empty lines are not indented", indent: "  ", count: 1, in: "a\n\nb", want: "  a\n\n  b"},
		{name: "trailing newline keeps line", indent: "-", count: 1, in: "a\n", want: "-a\n"},
		{name: "empty input", indent: "  ", count: 1, in: "", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			writeIndent(&buf, tt.indent, tt.count, tt.in)
			require.Equal(t, tt.want, buf.String())
		})
	}
}

func TestFilterNonNil(t *testing.T) {
	e1, e2 := plainErr{msg: "a"}, plainErr{msg: "b"}

	tests := []struct {
		name string
		in   []error
		want int
	}{
		{name: "nil slice", in: nil, want: 0},
		{name: "no nil keeps the slice", in: []error{e1, e2}, want: 2},
		{name: "drops nils", in: []error{e1, nil, e2}, want: 2},
		{name: "all nil", in: []error{nil, nil}, want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Len(t, filterNonNil(tt.in), tt.want)
		})
	}
}

func TestIsPlainJoinErr(t *testing.T) {
	a, b := noStack("a"), noStack("b")

	tests := []struct {
		name     string
		err      error
		children []error
		want     bool
	}{
		{name: "matches errors.Join layout", err: errors.Join(a, b), children: []error{a, b}, want: true},
		{name: "missing separator", err: plainErr{msg: "ab"}, children: []error{a, b}, want: false},
		{name: "prefix mismatch", err: plainErr{msg: "x\ny"}, children: []error{a, b}, want: false},
		{name: "leftover text", err: plainErr{msg: "a\nb!"}, children: []error{a, b}, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, isPlainJoinErr(tt.err, tt.children))
		})
	}
}

func TestErrfmtState(t *testing.T) {
	buf := getBuffer()
	defer buf.free()

	st := errFmtState{buf}

	require.True(t, st.Flag('+'))
	require.False(t, st.Flag('-'))
	_, ok := st.Width()
	require.False(t, ok)
	_, ok = st.Precision()
	require.False(t, ok)

	_, err := st.Write([]byte("x"))
	require.NoError(t, err)
	require.Equal(t, "x", buf.String())
}

// ── PanicToErr ──

func TestPanicToErr(t *testing.T) {
	tests := []struct {
		name    string
		fn      func() error
		wantNil bool
		wantIn  []string
	}{
		{name: "PanicToErr(nil)", fn: func() error { return PanicToErr(nil) }, wantNil: true},
		{name: "PanicToErr(error)", fn: func() error { return PanicToErr(errors.New("boom")) }, wantIn: []string{"panic: boom"}},
		{name: "PanicToErr(string)", fn: func() error { return PanicToErr("boom") }, wantIn: []string{"panic: boom"}},
		{
			name:   "PanicToErrWithMsg(error)",
			fn:     func() error { return PanicToErrWithMsg(errors.New("boom"), "ctx") },
			wantIn: []string{"ctx: boom"},
		},
		{
			name:   "PanicToErrWithMsg(error, empty)",
			fn:     func() error { return PanicToErrWithMsg(errors.New("boom"), "") },
			wantIn: []string{"boom"},
		},
		{
			name:   "PanicToErrWithMsg(value, empty)",
			fn:     func() error { return PanicToErrWithMsg(42, "") },
			wantIn: []string{"42"},
		},
		{
			name:   "PanicToErrWithMsg(value)",
			fn:     func() error { return PanicToErrWithMsg(42, "ctx") },
			wantIn: []string{"ctx: 42"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.fn()
			if tt.wantNil {
				require.Nil(t, err)
				return
			}
			require.NotNil(t, err)
			for _, want := range tt.wantIn {
				require.Contains(t, err.Error(), want)
			}
		})
	}
}

// ── buffer pool ──

func TestBufferPool(t *testing.T) {
	t.Run("recycles small buffers", func(t *testing.T) {
		b := getBuffer()
		_, _ = b.WriteString("x")
		b.free()

		again := getBuffer()
		defer again.free()
		require.Zero(t, again.Len(), "getBuffer must reset the buffer")
	})

	t.Run("drops oversized buffers", func(t *testing.T) {
		b := getBuffer()
		_, _ = b.Write(bytes.Repeat([]byte("x"), maxPoolBufCap+1))
		require.Greater(t, b.Cap(), maxPoolBufCap)

		b.free() // must not panic and must drop the buffer

		next := getBuffer()
		defer next.free()
		require.LessOrEqual(t, next.Cap(), maxPoolBufCap, "超大缓冲必须被丢弃而不是回收")
	})
}

// ── LoadOnceError ──

func TestLoadOnceError(t *testing.T) {
	e1 := errors.New("e1")
	e2 := errors.New("e2")

	tests := []struct {
		name      string
		add       []error
		load      func(e *LoadOnceError) error
		wantErr   []error
		wantHas   bool
		wantNilOn []error
	}{
		{name: "empty Has", wantHas: false},
		{name: "nil is ignored", add: []error{nil}, wantHas: false},
		{name: "single error", add: []error{e1}, load: (*LoadOnceError).LoadOnce, wantErr: []error{e1}, wantHas: true},
		{name: "joined errors", add: []error{e1, e2}, load: (*LoadOnceError).LoadOnce, wantErr: []error{e1, e2}, wantHas: true},
		{name: "Load returns errors", add: []error{e1}, load: (*LoadOnceError).Load, wantErr: []error{e1}, wantHas: true},
		{name: "Load on empty", load: (*LoadOnceError).Load, wantHas: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var e LoadOnceError
			for _, err := range tt.add {
				e.Add(err)
			}

			require.Equal(t, tt.wantHas, e.Has())
			if tt.load == nil {
				require.NoError(t, e.LoadOnce())
				return
			}

			err := tt.load(&e)
			if len(tt.wantErr) == 0 {
				require.NoError(t, err)
				return
			}
			for _, want := range tt.wantErr {
				require.ErrorIs(t, err, want)
			}
		})
	}
}

func TestLoadOnceErrorOnce(t *testing.T) {
	var e LoadOnceError

	require.NoError(t, e.LoadOnce(), "empty LoadOnce")
	e.Add(errors.New("boom"))
	require.Error(t, e.LoadOnce())
	require.NoError(t, e.LoadOnce(), "LoadOnce only reports once")
	require.True(t, e.Has(), "Has stays true after LoadOnce")
}

func TestJoinErrors(t *testing.T) {
	tests := []struct {
		name    string
		in      []error
		wantNil bool
	}{
		{name: "empty", in: nil, wantNil: true},
		{name: "single", in: []error{plainErr{msg: "a"}}},
		{name: "many", in: []error{plainErr{msg: "a"}, plainErr{msg: "b"}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := joinErrors(tt.in)
			if tt.wantNil {
				require.Nil(t, err)
				return
			}
			require.NotNil(t, err)
		})
	}
}
