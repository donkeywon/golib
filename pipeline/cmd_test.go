package pipeline

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/donkeywon/golib/util/cmds"

	"github.com/stretchr/testify/require"
)

func newReadyCmdWorker(t *testing.T, r io.Reader, w io.Writer, name string, args ...string) *cmdWorker {
	t.Helper()
	c := NewCmdWorker(name, args...).(*cmdWorker)
	if r != nil {
		c.ReadFromReader(r)
	}
	if w != nil {
		c.WriteToWriter(w)
	}
	require.NoError(t, c.Init(context.Background()))
	return c
}

func TestCmdWorker(t *testing.T) {
	tests := []struct {
		name     string
		cmd      string
		args     []string
		stdin    string
		cancel   bool
		newSink  func() io.Writer
		options  func(c *cmdWorker)
		wantOut  string
		wantErr  []string
		wantDump string
	}{
		{
			name:    "success writes stdout",
			cmd:     "echo",
			args:    []string{"hello cmd"},
			wantOut: "hello cmd\n",
		},
		{
			name:    "stdin is forwarded",
			cmd:     "cat",
			stdin:   "from stdin",
			wantOut: "from stdin",
		},
		{
			name:    "missing binary fails",
			cmd:     "definitely-not-exist-xyz",
			wantErr: []string{"exec cmd failed", "executable file not found"},
		},
		{
			name:    "signaled process is reported",
			cmd:     "sh",
			args:    []string{"-c", "kill -9 $$"},
			wantErr: []string{"exec cmd failed", "signal"},
		},
		{
			name:    "canceled context is reported",
			cmd:     "echo",
			args:    []string{"never run"},
			cancel:  true,
			wantErr: []string{"exec cmd failed"},
		},
		{
			name:    "options are applied",
			cmd:     "sh",
			args:    []string{"-c", "echo $PIPE_TEST_ENV"},
			options: func(c *cmdWorker) { c.WithOptions(cmds.EnvKVs("PIPE_TEST_ENV", "env-ok")) },
			wantOut: "env-ok\n",
		},
		{
			name:     "DumpStdout stacks on the pipeline writer",
			cmd:      "echo",
			args:     []string{"hello"},
			options:  func(c *cmdWorker) { c.WithOptions(cmds.DumpStdout(&bytes.Buffer{})) },
			wantOut:  "hello\n",
			wantDump: "hello\n",
		},
		{
			name:    "failure without stderr does not append it",
			cmd:     "sh",
			args:    []string{"-c", "exit 7"},
			wantErr: []string{"exec cmd failed"},
		},
		{
			name:    "failure with stderr appends it",
			cmd:     "sh",
			args:    []string{"-c", "echo boom-err 1>&2; exit 7"},
			wantErr: []string{"exec cmd failed", "stderr: boom-err"},
		},
		{
			name: "success with stderr still succeeds",
			cmd:  "sh",
			args: []string{"-c", "echo warn 1>&2"},
		},
		{
			name:    "graceful close error after success",
			cmd:     "echo",
			args:    []string{"ok"},
			newSink: func() io.Writer { return &closerWriter{err: errors.New("close boom")} },
			wantErr: []string{"close failed", "close boom"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			sink := io.Writer(&out)
			if tt.newSink != nil {
				sink = tt.newSink()
			}

			var r io.Reader
			if tt.stdin != "" {
				r = strings.NewReader(tt.stdin)
			}

			c := newReadyCmdWorker(t, r, sink, tt.cmd, tt.args...)
			if tt.options != nil {
				tt.options(c)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.cancel {
				cancel()
			}

			err := c.Run(ctx)

			for _, want := range tt.wantErr {
				require.ErrorContains(t, err, want)
			}
			if len(tt.wantErr) == 0 {
				require.NoError(t, err)
			}
			if tt.wantOut != "" {
				require.Equal(t, tt.wantOut, out.String())
			}
		})
	}
}

// TestCmdWorkerDumpStdoutStacking is the focused assertion for the DumpStdout
// wiring: the user option runs after the pipeline writer is installed, so both
// receive the output.
func TestCmdWorkerDumpStdoutStacking(t *testing.T) {
	var dump, out bytes.Buffer

	c := newReadyCmdWorker(t, nil, &out, "echo", "hello")
	c.WithOptions(cmds.DumpStdout(&dump))

	require.NoError(t, c.Run(context.Background()))
	require.Equal(t, "hello\n", out.String())
	require.Equal(t, "hello\n", dump.String())
}

func TestCmdWorkerStderrTruncated(t *testing.T) {
	var dump bytes.Buffer

	c := newReadyCmdWorker(t, nil, &bytes.Buffer{},
		"sh", "-c", "head -c 20000 /dev/zero | tr '\\0' 'x' 1>&2; printf TAIL-END 1>&2; exit 3")
	c.WithOptions(cmds.DumpStderr(&dump))

	err := c.Run(context.Background())

	require.Error(t, err)
	require.Less(t, len(err.Error()), 12*1024, "the error message must stay bounded")
	require.Contains(t, err.Error(), "stderr(truncated)")
	require.Contains(t, err.Error(), "TAIL-END", "the tail must be preserved in order")
	require.Equal(t, 20008, dump.Len(), "the user sink still receives the full stderr")
}

func TestCmdWorkerSupportZeroCopy(t *testing.T) {
	require.True(t, NewCmdWorker("echo").(*cmdWorker).SupportZeroCopy())
}

// ── keepLastWriter ──

func TestKeepLastWriter(t *testing.T) {
	type write struct {
		p    string
		want int
	}
	tests := []struct {
		name         string
		size         int64
		writes       []write
		wantBytes    string
		wantTruncate bool
	}{
		{
			name:      "partial fill",
			size:      8,
			writes:    []write{{"abc", 3}},
			wantBytes: "abc",
		},
		{
			name:      "exact fill is not truncation",
			size:      4,
			writes:    []write{{"abcd", 4}},
			wantBytes: "abcd",
		},
		{
			name:         "wraps and keeps the tail in order",
			size:         8,
			writes:       []write{{"0123456789", 10}},
			wantBytes:    "23456789",
			wantTruncate: true,
		},
		{
			name:         "continued writes keep order",
			size:         8,
			writes:       []write{{"0123456789", 10}, {"XY", 2}},
			wantBytes:    "456789XY",
			wantTruncate: true,
		},
		{
			name:      "empty write is a no-op",
			size:      4,
			writes:    []write{{"", 0}},
			wantBytes: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newKeepLastWriter(tt.size)

			for _, wr := range tt.writes {
				n, err := w.Write([]byte(wr.p))
				require.NoError(t, err)
				require.Equal(t, wr.want, n)
			}

			require.Equal(t, tt.wantBytes, string(w.Bytes()))
			require.Equal(t, tt.wantTruncate, w.Truncated())
		})
	}
}

func TestKeepLastWriterZeroSizePanics(t *testing.T) {
	require.PanicsWithValue(t, "keepLastWriter: zero length", func() { newKeepLastWriter(0) })
}
