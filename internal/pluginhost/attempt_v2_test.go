package pluginhost

import (
	"context"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginwire"
)

func TestV2AttemptPair(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := pluginwire.WithAttempt(parent)
	src := []byte("abc")
	first, b := pluginwire.RequestPair(ctx, src, src)
	if &first[0] == &src[0] || &first[0] != &b[0] {
		t.Fatal("snapshot identity")
	}
	for range 1000 {
		a, _ := pluginwire.RequestPair(ctx, src, src)
		if &a[0] != &first[0] {
			t.Fatal("copied per frame")
		}
	}
	for _, next := range []context.Context{pluginwire.WithAttempt(ctx), parent} {
		a, _ := pluginwire.RequestPair(next, src, src)
		if &a[0] == &first[0] {
			t.Fatal("leaked attempt")
		}
	}
	a, _ := pluginwire.RequestPair(ctx, []byte("abc"), src)
	if &a[0] == &first[0] {
		t.Fatal("reused replaced body")
	}
}
