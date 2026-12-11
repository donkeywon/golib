package kvs

import "sync"

type Map[K comparable, V any] struct {
	mu sync.RWMutex
	m  map[K]V
}

func (m *Map[K, V]) Store(k K, v V) {
	m.mu.Lock()
	if m.m == nil {
		m.m = make(map[K]V)
	}
	m.m[k] = v
	m.mu.Unlock()
}

func (m *Map[K, V]) Load(k K) (V, bool) {
	m.mu.RLock()
	v, exists := m.m[k]
	m.mu.RUnlock()
	return v, exists
}

func (m *Map[K, V]) LoadOrStore(k K, v V) (V, bool) {
	m.mu.RLock()
	vv, exists := m.m[k]
	m.mu.RUnlock()
	if exists {
		return vv, true
	}

	m.mu.Lock()
	if m.m == nil {
		m.m = make(map[K]V)
	}
	vv, exists = m.m[k]
	if exists {
		m.mu.Unlock()
		return vv, true
	}
	m.m[k] = v
	m.mu.Unlock()
	return v, false
}

func (m *Map[K, V]) LoadAndDelete(k K) (V, bool) {
	m.mu.Lock()
	v, exists := m.m[k]
	if !exists {
		m.mu.Unlock()
		var zero V
		return zero, false
	}
	delete(m.m, k)
	m.mu.Unlock()
	return v, true
}

func (m *Map[K, V]) Delete(k K) {
	m.mu.Lock()
	delete(m.m, k)
	m.mu.Unlock()
}

func (m *Map[K, V]) Range(f func(k K, v V) bool) {
	type entry struct {
		k K
		v V
	}

	m.mu.RLock()
	if len(m.m) == 0 {
		m.mu.RUnlock()
		return
	}
	entries := make([]entry, 0, len(m.m))
	for k, v := range m.m {
		entries = append(entries, entry{k: k, v: v})
	}
	m.mu.RUnlock()

	for i := range entries {
		if !f(entries[i].k, entries[i].v) {
			break
		}
	}
}
