package sync

import (
	"context"
	"errors"
	"time"
)

type writeTurnKey struct{}

type writeTurn struct {
	acquire func(context.Context) (func(), error)
	pass    context.Context
	// Limit cleanup on shutdown, but let a timed-out import save its progress.
	grace   time.Duration
	release func()
	err     error
}

// WithWriteTurn coordinates remote import writes with the archive owner.
func WithWriteTurn(ctx context.Context, acquire func(context.Context) (func(), error)) context.Context {
	return context.WithValue(ctx, writeTurnKey{}, &writeTurn{acquire: acquire, pass: ctx, grace: 5 * time.Second})
}

func (t *writeTurn) hold(ctx context.Context) (err error) {
	if t == nil {
		return nil
	}
	if t.err != nil || t.release != nil {
		return t.err
	}
	lockCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(t.pass, func() {
		if t.pass.Err() == context.Canceled {
			time.AfterFunc(t.grace, cancel)
		}
	})
	t.release, err = t.acquire(lockCtx)
	stop()
	cancel()
	if err != nil && !errors.Is(err, ctx.Err()) {
		t.err = err
	}
	return err
}

func (t *writeTurn) drop() {
	if t != nil && t.release != nil {
		t.release()
		t.release = nil
	}
}

func writeTurnFrom(ctx context.Context) *writeTurn {
	t, _ := ctx.Value(writeTurnKey{}).(*writeTurn)
	return t
}

// HoldWriteTurn acquires the archive owner's lock when one is configured.
func HoldWriteTurn(ctx context.Context) (func(), error) {
	t := writeTurnFrom(ctx)
	if err := t.hold(ctx); err != nil {
		return nil, err
	}
	return t.drop, nil
}
