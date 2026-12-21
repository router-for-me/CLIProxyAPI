package pluginhost

import (
	"context"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestV2FirstEmitOrClose(t *testing.T) {
	for _, activate := range []bool{true, false} {
		g := newStreamGate()
		if g.Await(context.Background(), false) == nil {
			t.Fatal("pre-commit accepted")
		}
		done := make(chan error, 1)
		go func() { done <- g.Await(context.Background(), true) }()
		<-g.waiting
		if g.Await(context.Background(), true) == nil {
			t.Fatal("duplicate producer")
		}
		if activate {
			if err := g.Activate(); err != nil {
				t.Fatal(err)
			}
		} else {
			g.Abort()
		}
		if err := <-done; (err == nil) != activate {
			t.Fatal(err)
		}
	}
}
func TestV2StreamBackpressure(t *testing.T) {
	b := newStreamBridge()
	ctx := context.Background()
	id, ch, closeStream := b.open(ctx)
	defer closeStream()
	send := func(i int) error { return b.emit(ctx, id, pluginapi.ExecutorStreamChunk{Payload: []byte{byte(i)}}) }
	for i := range 16 {
		if err := send(i); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() { done <- send(16) }()
	select {
	case <-done:
		t.Fatal("17th emit passed")
	default:
	}
	for i := range 17 {
		if (<-ch).Payload[0] != byte(i) {
			t.Fatal(i)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
