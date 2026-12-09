package iou

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewKeepLastWriter(t *testing.T) {
	t.Run("valid size", func(t *testing.T) {
		for _, n := range []int{1, 8, 1024} {
			w := NewKeepLastWriter(n)
			require.NotNil(t, w)
			assert.Len(t, w.b, n)
			assert.Empty(t, w.Bytes())
			assert.False(t, w.Truncated())
		}
	})

	t.Run("non-positive size panics", func(t *testing.T) {
		for _, n := range []int{0, -1} {
			assert.PanicsWithValue(t, "KeepLastWriter: non-positive length", func() { NewKeepLastWriter(n) })
		}
	})
}

// 每个用例是一串写入, 断言最终保留的尾部内容、累计字节数与截断标记。
func TestKeepLastWriter(t *testing.T) {
	tests := []struct {
		name          string
		size          int
		writes        []string
		want          string
		wantWritten   int64
		wantTruncated bool
	}{
		{name: "no writes", size: 8, want: "", wantWritten: 0},
		{name: "partial fill", size: 8, writes: []string{"abc"}, want: "abc", wantWritten: 3},
		{name: "exact fill is not truncation", size: 4, writes: []string{"abcd"}, want: "abcd", wantWritten: 4},
		{name: "empty write is a no-op", size: 4, writes: []string{"", "abc"}, want: "abc", wantWritten: 3},
		{name: "single big write keeps the tail", size: 8, writes: []string{"0123456789"}, want: "23456789", wantWritten: 10, wantTruncated: true},
		{name: "big write then small write keeps order", size: 8, writes: []string{"0123456789", "XY"}, want: "456789XY", wantWritten: 12, wantTruncated: true},
		{name: "small writes end on the boundary", size: 4, writes: []string{"ab", "cd"}, want: "abcd", wantWritten: 4},
		{name: "small writes wrap and rotate", size: 4, writes: []string{"abcde", "f"}, want: "cdef", wantWritten: 6, wantTruncated: true},
		{name: "every write wraps", size: 3, writes: []string{"a", "b", "c", "d"}, want: "bcd", wantWritten: 4, wantTruncated: true},
		{name: "write spanning both halves", size: 5, writes: []string{"abc", "def"}, want: "bcdef", wantWritten: 6, wantTruncated: true},
		{name: "size 1 big write", size: 1, writes: []string{"abc"}, want: "c", wantWritten: 3, wantTruncated: true},
		{name: "size 1 exact", size: 1, writes: []string{"a"}, want: "a", wantWritten: 1},
		{name: "exact multiple of size", size: 4, writes: []string{"abcdefgh"}, want: "efgh", wantWritten: 8, wantTruncated: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := NewKeepLastWriter(tc.size)

			for _, s := range tc.writes {
				n, err := w.Write([]byte(s))
				require.NoError(t, err)
				require.Equal(t, len(s), n, "Write 必须返回 len(p)")
			}

			assert.Equal(t, tc.want, string(w.Bytes()))
			assert.Equal(t, tc.wantWritten, w.written)
			assert.Equal(t, tc.wantTruncated, w.Truncated())
		})
	}
}

// 穷举 cap 1..7 x 总长 0..15 x 三种切分方式, 与"直接取尾部"的参考结果对比。
func TestKeepLastWriter_MatchesReference(t *testing.T) {
	pattern := []byte("0123456789abcde")

	chunkings := []struct {
		name  string
		split func(p []byte) [][]byte
	}{
		{"single write", func(p []byte) [][]byte { return [][]byte{p} }},
		{"one byte at a time", func(p []byte) [][]byte {
			out := make([][]byte, 0, len(p))
			for i := range p {
				out = append(out, p[i:i+1])
			}
			return out
		}},
		{"alternating 1/2/3", func(p []byte) [][]byte {
			var out [][]byte
			for i, step := 0, 1; i < len(p); step = step%3 + 1 {
				end := min(i+step, len(p))
				out = append(out, p[i:end])
				i = end
			}
			return out
		}},
	}

	for _, ck := range chunkings {
		t.Run(ck.name, func(t *testing.T) {
			for size := 1; size <= 7; size++ {
				for total := 0; total <= len(pattern); total++ {
					data := pattern[:total]
					w := NewKeepLastWriter(size)

					for _, chunk := range ck.split(data) {
						n, err := w.Write(chunk)
						require.NoError(t, err)
						require.Equal(t, len(chunk), n)
					}

					want := data
					if len(want) > size {
						want = want[len(want)-size:]
					}
					require.Equalf(t, string(want), string(w.Bytes()), "size=%d total=%d", size, total)
					require.Equalf(t, int64(total), w.written, "size=%d total=%d", size, total)
					require.Equalf(t, total > size, w.Truncated(), "size=%d total=%d", size, total)
				}
			}
		})
	}
}
