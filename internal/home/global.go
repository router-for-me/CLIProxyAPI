package home

import (
	"sync"
	"sync/atomic"
)

var currentClient atomic.Pointer[Client]

var reconnect struct {
	sync.Mutex
	published chan struct{}
	stopped   <-chan struct{}
}

// SetCurrent sets the active Home client without enabling a reconnect wait.
func SetCurrent(client *Client) {
	PublishCurrent(client, nil)
}

// PublishCurrent publishes a ready client. stopped belongs to the subscriber across reconnects.
func PublishCurrent(client *Client, stopped <-chan struct{}) {
	reconnect.Lock()
	defer reconnect.Unlock()
	currentClient.Store(client)
	if reconnect.published != nil {
		close(reconnect.published)
	}
	reconnect.stopped = stopped
	reconnect.published = nil
	if stopped != nil {
		reconnect.published = make(chan struct{})
	}
}

// ReconnectSignals returns the next publication and the current subscriber's stop signal.
// Read Current after taking this snapshot to avoid missing a publication.
func ReconnectSignals() (published, stopped <-chan struct{}) {
	reconnect.Lock()
	defer reconnect.Unlock()
	return reconnect.published, reconnect.stopped
}

// Current returns the active home client instance, if any.
func Current() *Client {
	return currentClient.Load()
}

// ClearCurrent removes the active home client.
func ClearCurrent() {
	SetCurrent(nil)
}

// ClearCurrentIf removes the active client only when it is client.
func ClearCurrentIf(client *Client) {
	if client != nil {
		currentClient.CompareAndSwap(client, nil)
	}
}
