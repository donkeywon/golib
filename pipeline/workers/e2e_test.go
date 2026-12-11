package workers

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/donkeywon/golib/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPipelineEndToEnd 用真实 worker 拼 pipeline, 覆盖集成路径。
func TestPipelineEndToEnd(t *testing.T) {
	t.Run("cmd to copy to buffer", func(t *testing.T) {
		var out bytes.Buffer
		p := pipeline.New().
			From(bytes.NewReader([]byte("hello pipeline"))).
			Stage(NewCmd("cat")).
			Stage(NewCopy(4096)).
			To(&out)

		require.NoError(t, p.Run(context.Background()))
		assert.Equal(t, "hello pipeline", out.String())
	})

	t.Run("copy to cmd to buffer", func(t *testing.T) {
		var out bytes.Buffer
		p := pipeline.New().
			From(bytes.NewReader([]byte("reverse path"))).
			Stage(NewCopy(7)).
			Stage(NewCmd("cat")).
			To(&out)

		require.NoError(t, p.Run(context.Background()))
		assert.Equal(t, "reverse path", out.String())
	})

	t.Run("cmd to cmd zero copy", func(t *testing.T) {
		var out bytes.Buffer
		p := pipeline.New().
			From(bytes.NewReader([]byte("via two commands"))).
			Stage(NewCmd("cat")).
			Stage(NewCmd("cat")).
			To(&out)

		require.NoError(t, p.Run(context.Background()))
		assert.Equal(t, "via two commands", out.String())
	})

	t.Run("failing cmd fails the pipeline", func(t *testing.T) {
		p := pipeline.New().
			From(bytes.NewReader([]byte("x"))).
			Stage(NewCmd("sh", "-c", "cat; exit 5")).
			To(io.Discard)

		err := p.Run(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exec cmd failed")
	})

	t.Run("cancel unwinds cmd chain", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		p := pipeline.New().
			From(bytes.NewReader([]byte("x"))).
			Stage(NewCmd("sh", "-c", "exec sleep 30").WithAbortDelay(time.Second)).
			Stage(NewCopy(4096)).
			To(io.Discard)

		done := make(chan error, 1)
		go func() {
			time.Sleep(200 * time.Millisecond)
			cancel()
		}()
		go func() { done <- p.Run(ctx) }()

		select {
		case err := <-done:
			require.Error(t, err, "取消后 pipeline 必须返回")
		case <-time.After(15 * time.Second):
			t.Fatal("pipeline did not return after cancel")
		}
	})
}
