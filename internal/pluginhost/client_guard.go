package pluginhost

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
)

var errPluginClientClosed = errors.New("plugin client is closed")

type pluginCallFinishKey struct{}

type pluginCallFinishHook struct {
	once    sync.Once
	claimed atomic.Bool
	fn      func()
}

func withPluginCallFinish(ctx context.Context, fn func()) (context.Context, func()) {
	if ctx == nil {
		ctx = context.Background()
	}
	hook := &pluginCallFinishHook{fn: fn}
	return context.WithValue(ctx, pluginCallFinishKey{}, hook), func() {
		if !hook.claimed.Load() {
			hook.once.Do(hook.fn)
		}
	}
}

func claimPluginCallFinish(ctx context.Context) func() {
	if ctx == nil {
		return nil
	}
	hook, ok := ctx.Value(pluginCallFinishKey{}).(*pluginCallFinishHook)
	if !ok || hook == nil || !hook.claimed.CompareAndSwap(false, true) {
		return nil
	}
	return func() {
		hook.once.Do(hook.fn)
	}
}

type guardedPluginClient struct {
	mu             sync.Mutex
	cond           *sync.Cond
	inner          pluginClient
	instance       *hostCallbackInstance
	artifactDigest string
	binary         bool
	calls          int
	closed         bool
	shutdownDone   chan struct{}
}

func newGuardedPluginClient(inner pluginClient) *guardedPluginClient {
	instance := pluginCallbackInstance(inner)
	if instance == nil {
		instance = &hostCallbackInstance{}
	}
	client := &guardedPluginClient{
		inner:          inner,
		binary:         usesV2(inner),
		instance:       instance,
		artifactDigest: pluginArtifactSHA256(inner),
		shutdownDone:   make(chan struct{}),
	}
	client.cond = sync.NewCond(&client.mu)
	return client
}

func (c *guardedPluginClient) callbackInstance() *hostCallbackInstance {
	if c == nil {
		return nil
	}
	return c.instance
}

func (c *guardedPluginClient) artifactSHA256() string {
	if c == nil {
		return ""
	}
	return c.artifactDigest
}

func pluginCallbackInstance(client pluginClient) *hostCallbackInstance {
	if client == nil {
		return nil
	}
	if provider, ok := client.(interface{ callbackInstance() *hostCallbackInstance }); ok {
		return provider.callbackInstance()
	}
	return nil
}

func pluginArtifactSHA256(client pluginClient) string {
	if client == nil {
		return ""
	}
	if provider, ok := client.(interface{ artifactSHA256() string }); ok {
		return strings.ToLower(strings.TrimSpace(provider.artifactSHA256()))
	}
	return ""
}

func (c *guardedPluginClient) Call(ctx context.Context, method string, request []byte) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return guardedCall(ctx, c, func(inner pluginClient) ([]byte, error) { return inner.Call(ctx, method, request) })
}
func guardedCall[T any](ctx context.Context, c *guardedPluginClient, invoke func(pluginClient) (T, error)) (T, error) {
	var zero T
	inner, errAcquire := c.acquire()
	if errAcquire != nil {
		return zero, errAcquire
	}
	if ctx == nil {
		ctx = context.Background()
	}
	onFinish := claimPluginCallFinish(ctx)
	result := make(chan guardedPluginCallResult[T], 1)
	go func() {
		defer c.release()
		defer func() {
			if recovered := recover(); recovered != nil {
				if onFinish != nil {
					onFinish()
				}
				result <- guardedPluginCallResult[T]{recovered: recovered}
			}
		}()
		response, errCall := invoke(inner)
		if onFinish != nil {
			onFinish()
		}
		result <- guardedPluginCallResult[T]{response: response, err: errCall}
	}()
	select {
	case callResult := <-result:
		if callResult.recovered != nil {
			panic(callResult.recovered)
		}
		return callResult.response, callResult.err
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

type guardedPluginCallResult[T any] struct {
	response  T
	err       error
	recovered any
}

func (c *guardedPluginClient) acquire() (pluginClient, error) {
	if c == nil {
		return nil, errPluginClientClosed
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.inner == nil {
		return nil, errPluginClientClosed
	}
	c.calls++
	return c.inner, nil
}

func (c *guardedPluginClient) release() {
	c.mu.Lock()
	c.calls--
	if c.calls == 0 {
		c.cond.Broadcast()
	}
	c.mu.Unlock()
}

func (c *guardedPluginClient) Shutdown() {
	c.ShutdownContext(context.Background())
}

// ShutdownContext detaches the client immediately and waits for active calls only
// until ctx is canceled. Detached cleanup continues asynchronously when needed.
func (c *guardedPluginClient) ShutdownContext(ctx context.Context) {
	if c == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	c.mu.Lock()
	if c.closed {
		done := c.shutdownDone
		c.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
		}
		return
	}
	c.closed = true
	inner := c.inner
	c.inner = nil
	done := c.shutdownDone
	c.mu.Unlock()

	go func() {
		c.mu.Lock()
		for c.calls > 0 {
			c.cond.Wait()
		}
		c.mu.Unlock()
		if inner != nil {
			inner.Shutdown()
		}
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
	}
}
