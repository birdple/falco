package handlers

import (
	"context"
	"sync"
)

type flightGroup struct {
	mu    sync.Mutex
	calls map[string]*flightCall
}

type flightCall struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	value   any
	err     error
}

// Do shares work while at least one caller remains interested in its result.
func (g *flightGroup) Do(ctx context.Context, key string, work func(context.Context) (any, error)) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g.mu.Lock()
	if g.calls == nil {
		g.calls = make(map[string]*flightCall)
	}
	call := g.calls[key]
	if call == nil {
		workCtx, cancel := context.WithCancel(context.Background())
		call = &flightCall{done: make(chan struct{}), cancel: cancel}
		g.calls[key] = call
		go func() {
			value, err := work(workCtx)
			g.mu.Lock()
			call.value, call.err = value, err
			if g.calls[key] == call {
				delete(g.calls, key)
			}
			close(call.done)
			g.mu.Unlock()
			cancel()
		}()
	}
	call.waiters++
	g.mu.Unlock()
	select {
	case <-ctx.Done():
		g.mu.Lock()
		call.waiters--
		if call.waiters == 0 && g.calls[key] == call {
			delete(g.calls, key)
			call.cancel()
		}
		g.mu.Unlock()
		return nil, ctx.Err()
	case <-call.done:
		return call.value, call.err
	}
}
