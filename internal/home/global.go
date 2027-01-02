package home

import (
	"context"
	"sync/atomic"
	"time"
)

type reconnectStartKey struct{}

// WithReconnectStart shares the first admission wait across HTTP and SDK
// contexts without imposing a deadline on the upstream execution.
func WithReconnectStart(ctx context.Context, start time.Time) context.Context {
	if start.IsZero() || !ReconnectStart(ctx).IsZero() {
		return ctx
	}
	return context.WithValue(ctx, reconnectStartKey{}, start)
}

// ReconnectStart returns zero until the first Home admission wait.
func ReconnectStart(ctx context.Context) time.Time {
	start, _ := ctx.Value(reconnectStartKey{}).(time.Time)
	return start
}

var currentClient atomic.Pointer[Client]

// SetCurrent sets the active home client used by runtime integrations.
func SetCurrent(client *Client) {
	currentClient.Store(client)
}

// Current returns the active home client instance, if any.
func Current() *Client {
	return currentClient.Load()
}

// ClearCurrent removes the active home client.
func ClearCurrent() {
	currentClient.Store(nil)
}

// ClearCurrentIf removes the active client only when it is client.
func ClearCurrentIf(client *Client) {
	if client != nil {
		currentClient.CompareAndSwap(client, nil)
	}
}
