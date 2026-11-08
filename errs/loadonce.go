package errs

import (
	"errors"
	"sync"
)

type LoadOnceError struct {
	mu     sync.RWMutex
	errs   []error
	loaded bool
}

func (e *LoadOnceError) Has() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return len(e.errs) > 0
}

func (e *LoadOnceError) LoadOnce() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.loaded || len(e.errs) == 0 {
		return nil
	}
	e.loaded = true
	return errors.Join(e.errs...)
}

func (e *LoadOnceError) Load() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.errs) == 0 {
		return nil
	}
	e.loaded = true
	return errors.Join(e.errs...)
}

func (e *LoadOnceError) Add(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.errs = append(e.errs, err)
}
