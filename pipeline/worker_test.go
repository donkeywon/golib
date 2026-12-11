package pipeline

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWorkerFunc(t *testing.T) {
	tests := []struct {
		name string
		f    WorkerFunc
		err  error
	}{
		{"nil error", WorkerFunc(func(context.Context, io.Reader, io.Writer) error { return nil }), nil},
		{"error", WorkerFunc(func(context.Context, io.Reader, io.Writer) error { return errBoom }), errBoom},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.f.Run(context.Background(), nil, nil)
			if tc.err == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tc.err)
		})
	}
}

func TestIsZeroCopy(t *testing.T) {
	tests := []struct {
		name string
		w    Worker
		want bool
	}{
		{"not a ZeroCopyWorker", noopWorker{}, false},
		{"declares false", zcWorker{zc: false}, false},
		{"declares true", zcWorker{zc: true}, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isZeroCopy(tc.w))
		})
	}
}

func TestWorkerAbortDelay(t *testing.T) {
	tests := []struct {
		name string
		w    Worker
		want time.Duration
	}{
		{"not an AbortDelayer", noopWorker{}, 0},
		{"positive delay", delayedDrainWorker{d: 5 * time.Second}, 5 * time.Second},
		{"negative clamped", delayedDrainWorker{d: -time.Second}, 0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, workerAbortDelay(tc.w))
		})
	}
}
