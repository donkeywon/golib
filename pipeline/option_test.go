package pipeline

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWrapReaderAndWriter(t *testing.T) {
	s := &stage{}
	WrapReader(BufRead(8), nil)(s)
	WrapWriter(BufWrite(8), nil)(s)
	assert.Len(t, s.rWrappers, 2)
	assert.Len(t, s.wWrappers, 2)
}

func TestBufRead(t *testing.T) {
	w := BufRead(64)(strings.NewReader("buf data"))
	require.NotNil(t, w)
	assert.Equal(t, "buf data", readAllT(t, w))
}

func TestBufWrite(t *testing.T) {
	var buf bytes.Buffer
	w := BufWrite(64)(&buf)
	require.NotNil(t, w)
	_, err := w.Write([]byte("written"))
	require.NoError(t, err)

	// bufio.Writer 需要 flush 才落底
	f, ok := w.(interface{ Flush() error })
	require.True(t, ok)
	require.NoError(t, f.Flush())
	assert.Equal(t, "written", buf.String())
}

func TestAsyncWrite(t *testing.T) {
	var buf bytes.Buffer
	w := AsyncWrite()(&buf)
	require.NotNil(t, w)

	_, err := w.Write([]byte("async data"))
	require.NoError(t, err)
	if c, ok := w.(io.Closer); ok {
		require.NoError(t, c.Close())
	}
	assert.Equal(t, "async data", buf.String())
}

// 失败路径下 AsyncWrite 必须丢弃缓冲而不是 flush 给下游。
func TestAsyncWriteDropsBufferOnFailure(t *testing.T) {
	var dst bytes.Buffer
	p := New().
		From(strings.NewReader("hello world")).
		Stage(copyThenFailWorker{}).
		To(&dst, AsyncWrite())

	require.Error(t, p.Run(t.Context()))
	assert.Empty(t, dst.String(), "流水线失败时不得把 AsyncWriter 缓冲的尾巴 flush 给下游")
}

func TestTee(t *testing.T) {
	t.Run("empty panics", func(t *testing.T) {
		assert.PanicsWithValue(t, "empty tee", func() { Tee() })
	})

	t.Run("nil writer panics", func(t *testing.T) {
		var b *bytes.Buffer
		assert.PanicsWithValue(t, "nil tee writer", func() { Tee(b) })
	})

	t.Run("single side", func(t *testing.T) {
		var side bytes.Buffer
		wr := Tee(&side)(strings.NewReader("abc"))
		require.NotNil(t, wr)
		assert.Equal(t, "abc", readAllT(t, wr))
		assert.Equal(t, "abc", side.String())
	})

	t.Run("multi side", func(t *testing.T) {
		var s1, s2 bytes.Buffer
		wr := Tee(&s1, &s2)(strings.NewReader("xyz"))
		require.NotNil(t, wr)
		assert.Equal(t, "xyz", readAllT(t, wr))
		assert.Equal(t, "xyz", s1.String())
		assert.Equal(t, "xyz", s2.String())
	})

	t.Run("close sides graceful and force", func(t *testing.T) {
		f := &flusherNoErrT{}
		wr := Tee(f)(strings.NewReader("q"))
		require.NotNil(t, wr)
		_, _ = io.ReadAll(wr)

		require.NoError(t, closeReader(wr, nil))
		assert.Equal(t, 1, f.n, "graceful 关闭必须 flush 副 writer")

		f.n = 0
		require.NoError(t, closeReader(wr, errBoom))
		assert.Zero(t, f.n, "force 关闭不得 flush")
	})
}

func TestMultiWrite(t *testing.T) {
	t.Run("empty panics", func(t *testing.T) {
		assert.PanicsWithValue(t, "empty multi write", func() { MultiWrite() })
	})

	t.Run("nil writer panics", func(t *testing.T) {
		var b *bytes.Buffer
		assert.PanicsWithValue(t, "nil multi writer", func() { MultiWrite(b) })
	})

	t.Run("single side", func(t *testing.T) {
		var dst, side bytes.Buffer
		w := MultiWrite(&side)(&dst)
		require.NotNil(t, w)
		_, err := w.Write([]byte("data"))
		require.NoError(t, err)
		assert.Equal(t, "data", dst.String())
		assert.Equal(t, "data", side.String())
	})

	t.Run("multi side", func(t *testing.T) {
		var dst, s1, s2 bytes.Buffer
		w := MultiWrite(&s1, &s2)(&dst)
		require.NotNil(t, w)
		_, err := w.Write([]byte("multi"))
		require.NoError(t, err)
		assert.Equal(t, "multi", dst.String())
		assert.Equal(t, "multi", s1.String())
		assert.Equal(t, "multi", s2.String())
	})

	t.Run("write string", func(t *testing.T) {
		var dst, side bytes.Buffer
		w := MultiWrite(&side)(&dst)
		sw, ok := w.(io.StringWriter)
		require.True(t, ok)
		_, err := sw.WriteString("str")
		require.NoError(t, err)
		assert.Equal(t, "str", dst.String())
		assert.Equal(t, "str", side.String())
	})

	t.Run("close sides graceful and force", func(t *testing.T) {
		f := &flusherNoErrT{}
		var dst bytes.Buffer
		w := MultiWrite(f)(&dst)
		require.NotNil(t, w)
		_, _ = w.Write([]byte("x"))

		require.NoError(t, closeWriter(w, nil))
		assert.Equal(t, 1, f.n)

		f.n = 0
		require.NoError(t, closeWriter(w, errBoom))
		assert.Zero(t, f.n)
	})
}
