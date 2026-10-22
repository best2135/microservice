// Package worker runs a function on a timer as a lifecycle.Server: the shape
// of every scheduled background job here (shipping's courier, cart expiry).
package worker

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// Func does one round of work. Returning more=true runs another round at
// once (a full batch suggests more is waiting) instead of waiting a tick.
type Func func(ctx context.Context) (more bool, err error)

// Periodic calls fn every interval until Shutdown.
type Periodic struct {
	name     string
	interval time.Duration
	fn       Func
	logger   *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
}

// New builds a periodic worker.
func New(name string, interval time.Duration, logger *slog.Logger, fn Func) *Periodic {
	ctx, cancel := context.WithCancel(context.Background())
	return &Periodic{name: name, interval: interval, fn: fn, logger: logger, ctx: ctx, cancel: cancel, done: make(chan struct{})}
}

func (p *Periodic) Name() string { return p.name }

// Serve runs rounds until Shutdown. A failed round (say, the database is
// down) is logged and retried on the next tick.
func (p *Periodic) Serve() error {
	defer close(p.done)
	t := time.NewTicker(p.interval)
	defer t.Stop()
	for {
		select {
		case <-p.ctx.Done():
			return nil
		case <-t.C:
		}
		for {
			more, err := p.fn(p.ctx)
			if err != nil && p.ctx.Err() == nil {
				p.logger.Warn(p.name+": round failed", slog.Any("error", err))
			}
			if err != nil || !more || p.ctx.Err() != nil {
				break
			}
		}
	}
}

// Shutdown stops after the current round.
func (p *Periodic) Shutdown(ctx context.Context) error {
	p.once.Do(p.cancel)
	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
		return errors.Join(errors.New(p.name+" did not stop in time"), ctx.Err())
	}
}
