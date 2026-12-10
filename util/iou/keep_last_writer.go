package iou

const defaultKeepLastInitCap = 4096

type KeepLastWriter struct {
	buf     []byte
	maxCap  int
	offset  int
	written int64
}

func NewKeepLastWriter(n int) *KeepLastWriter {
	if n <= 0 {
		panic("KeepLastWriter: non-positive length")
	}
	return &KeepLastWriter{maxCap: n}
}

func (l *KeepLastWriter) Write(p []byte) (int, error) {
	total := len(p)
	if total == 0 {
		return 0, nil
	}
	l.written += int64(total)

	if total >= l.maxCap {
		if cap(l.buf) < l.maxCap {
			l.buf = make([]byte, l.maxCap)
		} else {
			l.buf = l.buf[:l.maxCap]
		}
		copy(l.buf, p[total-l.maxCap:])
		l.offset = 0
		return total, nil
	}

	if len(l.buf) < l.maxCap {
		remain := l.maxCap - len(l.buf)
		if total <= remain {
			l.grow(len(l.buf) + total)
			l.buf = append(l.buf, p...)
			return total, nil
		}
		l.grow(l.maxCap)
		l.buf = append(l.buf, p[:remain]...)
		l.offset = copy(l.buf, p[remain:])
		return total, nil
	}

	first := copy(l.buf[l.offset:], p)
	l.offset += first
	if l.offset == l.maxCap {
		l.offset = 0
	}
	if first < total {
		l.offset = copy(l.buf, p[first:])
	}
	return total, nil
}

func (l *KeepLastWriter) grow(need int) {
	if need <= cap(l.buf) {
		return
	}
	newCap := l.maxCap
	bufCap := cap(l.buf)
	if bufCap == 0 {
		newCap = min(max(defaultKeepLastInitCap, need), l.maxCap)
	} else if bufCap < l.maxCap/2 {
		newCap = max(bufCap*2, need)
	}
	nb := make([]byte, len(l.buf), newCap)
	copy(nb, l.buf)
	l.buf = nb
}

func (l *KeepLastWriter) Bytes() []byte {
	if l.offset == 0 {
		return l.buf
	}
	out := make([]byte, len(l.buf))
	n := copy(out, l.buf[l.offset:])
	copy(out[n:], l.buf[:l.offset])
	return out
}

func (l *KeepLastWriter) Truncated() bool {
	return l.written > int64(l.maxCap)
}
