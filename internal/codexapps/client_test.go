package codexapps

import (
	"context"
	"net/http"
	"testing"
)

type cleanupTransport func(*http.Request) (*http.Response, error)

func (f cleanupTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestSessionClosePropagatesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	called := false
	client := &http.Client{Transport: cleanupTransport(func(req *http.Request) (*http.Response, error) {
		called = true
		if req.Method != http.MethodDelete {
			t.Fatalf("unexpected method %s", req.Method)
		}
		cancel()
		if req.Context().Err() != context.Canceled {
			t.Error("DELETE detached from caller cancellation")
		}
		return nil, context.Canceled
	})}
	s := Session{client: client, sessionID: "fixture"}
	s.Close(ctx)
	if !called {
		t.Fatal("missing session DELETE")
	}
}
