package iou

type KeepLastWriter struct {
	b       []byte
	offset  int
	written int64
	full    bool
}

func NewKeepLastWriter(n int) *KeepLastWriter {
	if n <= 0 {
		panic("KeepLastWriter: non-positive length")
	}
	return &KeepLastWriter{b: make([]byte, n)}
}

func (l *KeepLastWriter) Write(p []byte) (int, error) {
	total := len(p)
	if total == 0 {
		return 0, nil
	}
	l.written += int64(total)

	capN := len(l.b)
	if total >= capN {
		copy(l.b, p[total-capN:])
		l.offset = 0
		l.full = true
		return total, nil
	}

	first := copy(l.b[l.offset:], p)
	l.offset += first
	if l.offset == capN {
		l.offset = 0
		l.full = true
	}
	if first < total {
		l.offset = copy(l.b, p[first:])
	}
	return total, nil
}

func (l *KeepLastWriter) Bytes() []byte {
	if !l.full {
		return l.b[:l.offset]
	}
	if l.offset == 0 {
		return l.b
	}
	out := make([]byte, len(l.b))
	n := copy(out, l.b[l.offset:])
	copy(out[n:], l.b[:l.offset])
	return out
}

func (l *KeepLastWriter) Truncated() bool {
	return l.written > int64(len(l.b))
}
