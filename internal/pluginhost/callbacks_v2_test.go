package pluginhost

import (
	"context"
	"testing"

	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
)

func TestV2CallbackParity(t *testing.T) {
	h := &Host{}
	n := 0
	for k, m := range binaryMethods {
		if k.Direction != wire.Host {
			continue
		}
		n++
		in, err := encodeV2(k, wire.Request, m.request())
		if err != nil {
			t.Fatal(err)
		}
		instance := &hostCallbackInstance{}
		instance.closed.Store(true)
		if _, e := h.fromV2(withHostCallbackIdentity(context.Background(), "owner", instance), in); e == nil {
			t.Fatal(k)
		}
	}
	if n != 23 {
		t.Fatal(n)
	}
}
