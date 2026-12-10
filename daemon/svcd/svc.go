package svcd

import "context"

type Svc interface {
	Init(ctx context.Context) error
}
