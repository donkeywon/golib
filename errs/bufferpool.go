package errs

import (
	"bytes"
	"sync"
)

const maxPoolBufCap = 64 << 10

// for zero dep.
var _bufferPool = sync.Pool{
	New: func() any {
		return new(buffer)
	},
}

type buffer struct {
	bytes.Buffer
}

func getBuffer() *buffer {
	b := _bufferPool.Get().(*buffer)
	b.Reset()
	return b
}

func (b *buffer) free() {
	if b.Cap() > maxPoolBufCap {
		return
	}
	_bufferPool.Put(b)
}
