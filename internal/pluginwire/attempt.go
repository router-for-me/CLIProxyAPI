// Package pluginwire scopes read-only translation inputs to one stream attempt.
package pluginwire

import (
	"bytes"
	"context"
	"sync"
)

type attemptKey struct{}
type attempt struct {
	mu                                  sync.Mutex
	original, translated, first, second []byte
	closed                              bool
}

func WithAttempt(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	a := new(attempt)
	context.AfterFunc(ctx, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.closed = true
		a.original = nil
		a.translated = nil
		a.first = nil
		a.second = nil
	})
	return context.WithValue(ctx, attemptKey{}, a)
}
func same(a, b []byte) bool {
	return len(a) == len(b) && (len(a) == 0 && (a == nil) == (b == nil) || len(a) > 0 && &a[0] == &b[0])
}
func snapshot(a, b []byte) ([]byte, []byte) {
	x := bytes.Clone(a)
	if same(a, b) {
		return x, x
	}
	return x, bytes.Clone(b)
}

// RequestPair expects immutable inputs from the stream translator. Replacing either source invalidates the pair.
func RequestPair(ctx context.Context, original, translated []byte) ([]byte, []byte) {
	var a *attempt
	if ctx != nil {
		a, _ = ctx.Value(attemptKey{}).(*attempt)
	}
	if a == nil {
		return snapshot(original, translated)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return snapshot(original, translated)
	}
	if !same(a.original, original) || !same(a.translated, translated) {
		a.original, a.translated = original, translated
		a.first, a.second = snapshot(original, translated)
	}
	return a.first, a.second
}
