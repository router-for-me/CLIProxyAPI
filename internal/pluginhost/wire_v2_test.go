package pluginhost

import (
	"testing"

	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestV2MethodParity(t *testing.T) {
	if len(binaryMethods) != 76 {
		t.Fatal(len(binaryMethods))
	}
	for k, m := range binaryMethods {
		if !k.Valid() {
			t.Fatal(k)
		}
		for i, makeValue := range []func() any{m.request, m.result} {
			obj := makeValue()
			f, err := encodeV2(k, uint32(i+1), obj)
			if err != nil {
				t.Fatalf("%s: %v", k.Name(), err)
			}
			if err = decodeV2(f, makeValue()); err != nil {
				t.Fatalf("%s: %v", k.Name(), err)
			}
		}
	}
}
func TestV2FieldCoverage(t *testing.T) {
	req := rpcExecutorRequest{ExecutorRequest: pluginapi.ExecutorRequest{Payload: []byte{255, 0}, Metadata: map[string]any{"counter": uint64(1<<63 + 1), "local": func() {}}}, HostCallbackID: "owner"}
	k, _ := wire.Lookup(wire.Plugin, "executor.execute")
	f, err := encodeV2(k, wire.Request, req)
	if err != nil {
		t.Fatal(err)
	}
	var got rpcExecutorRequest
	if err = decodeV2(f, &got); err != nil || got.HostCallbackID != "owner" || got.Metadata["counter"] != req.Metadata["counter"] || len(got.Metadata) != 1 || len(got.Payload) != 2 {
		t.Fatalf("%+v: %v", got, err)
	}
}
