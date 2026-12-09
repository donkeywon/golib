package iou

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errBoom = errors.New("boom")

type chunk struct {
	data string
	err  error
}

// chunkReader 按顺序返回预置的 (n, err), 用完后返回 io.EOF。
type chunkReader struct {
	chunks []chunk
}

func (r *chunkReader) Read(p []byte) (int, error) {
	if len(r.chunks) == 0 {
		return 0, io.EOF
	}
	c := r.chunks[0]
	r.chunks = r.chunks[1:]
	return copy(p, c.data), c.err
}

type negReader struct{}

func (negReader) Read([]byte) (int, error) { return -1, nil }

func TestReadFill(t *testing.T) {
	tests := []struct {
		name      string
		bufLen    int
		reader    io.Reader
		wantN     int
		wantErr   error
		wantBuf   string
		wantPanic any
	}{
		{name: "exact fill", bufLen: 3, reader: strings.NewReader("abc"), wantN: 3, wantBuf: "abc"},
		{name: "short then eof", bufLen: 5, reader: strings.NewReader("ab"), wantN: 2, wantErr: io.EOF, wantBuf: "ab"},
		{name: "zero buffer", bufLen: 0, reader: strings.NewReader("abc"), wantN: 0},
		{
			name: "read error", bufLen: 4,
			reader:  &chunkReader{chunks: []chunk{{err: errBoom}}},
			wantN:   0,
			wantErr: errBoom,
		},
		{
			name: "partial then error", bufLen: 4,
			reader:  &chunkReader{chunks: []chunk{{data: "ab"}, {err: errBoom}}},
			wantN:   2,
			wantErr: errBoom,
			wantBuf: "ab",
		},
		{
			name: "chunked until full", bufLen: 4,
			reader:  &chunkReader{chunks: []chunk{{data: "ab"}, {data: "cd"}, {data: "ef"}}},
			wantN:   4,
			wantBuf: "abcd",
		},
		{
			name: "negative count panics", bufLen: 4,
			reader:    negReader{},
			wantPanic: "iou.ReadFill: reader returned negative count from Read",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			buf := make([]byte, tc.bufLen)

			if tc.wantPanic != nil {
				assert.PanicsWithValue(t, tc.wantPanic, func() { _, _ = ReadFill(buf, tc.reader) })
				return
			}

			n, err := ReadFill(buf, tc.reader)
			assert.Equal(t, tc.wantN, n)
			if tc.wantErr == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.wantErr)
			}
			assert.Equal(t, tc.wantBuf, string(buf[:n]))
		})
	}
}
