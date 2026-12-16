package svcd

import "context"

// Svc is a stateless service: it is initialized once and then only serves calls.
type Svc interface {
	Init(ctx context.Context) error
}
