package pluginhost

import (
	"context"
	"errors"
	"sync"
)

var errStreamNotReady = errors.New("stream is not active")

// A stream is reserved until the main call commits an explicit ASYNC response.
type streamGate struct {
	mu                       sync.Mutex
	owner                    *hostCallbackInstance
	ready, waiting           chan struct{}
	active, aborted, claimed bool
}

func newStreamGate() *streamGate {
	return &streamGate{ready: make(chan struct{}), waiting: make(chan struct{})}
}
func (g *streamGate) Activate() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active || g.aborted || g.owner != nil && g.owner.closed.Load() {
		return errStreamBridgeClosed
	}
	g.active = true
	close(g.ready)
	return nil
}
func (g *streamGate) Abort() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.aborted && !g.active {
		close(g.ready)
	}
	g.aborted = true
}
func (g *streamGate) Await(ctx context.Context, wait bool) error {
	g.mu.Lock()
	if g.aborted || g.owner != nil && g.owner.closed.Load() {
		g.mu.Unlock()
		return errStreamBridgeClosed
	}
	if g.active {
		g.mu.Unlock()
		return ctx.Err()
	}
	if !wait || g.claimed {
		g.mu.Unlock()
		return errStreamNotReady
	}
	g.claimed = true
	close(g.waiting)
	g.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-g.ready:
		return g.Await(ctx, false)
	}
}
func (b *streamBridge) awaitV2(ctx context.Context, id string, wait bool) error {
	if b == nil {
		return errStreamBridgeClosed
	}
	b.mu.Lock()
	s := b.streams[id]
	b.mu.Unlock()
	if !s.matchesCaller(hostCallbackPluginIDFromContext(ctx), hostCallbackInstanceFromContext(ctx)) || s.gate == nil {
		return errStreamBridgeClosed
	}
	return s.gate.Await(ctx, wait)
}

// Retiring an instance does not affect another generation of the same plugin.
func (b *streamBridge) closeInstance(pluginID string, instance *hostCallbackInstance) {
	if b == nil || instance == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, s := range b.streams {
		if s.matchesCaller(pluginID, instance) {
			delete(b.streams, id)
			s.abortStream()
		}
	}
}
