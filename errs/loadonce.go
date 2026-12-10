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
	return joinErrors(e.errs)
}

func (e *LoadOnceError) Load() error {
	e.mu.RLock()
	count := len(e.errs)
	e.mu.RUnlock()
	if count == 0 {
		return nil
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.errs) == 0 {
		return nil
	}
	e.loaded = true
	return joinErrors(e.errs)
}

func (e *LoadOnceError) Add(err error) {
	if err == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.errs = append(e.errs, err)
	e.loaded = false
}

func joinErrors(errs []error) error {
	switch len(errs) {
	case 0:
		return nil
	case 1:
		return errs[0]
	default:
		return errors.Join(errs...)
	}
}
