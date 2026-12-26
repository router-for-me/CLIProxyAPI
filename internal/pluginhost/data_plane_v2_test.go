package pluginhost

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// A plugin loaded over ABI v2 is only ever called through the binary transport,
// so both data-plane methods must exist there: a method ID in the wire table and
// a record schema for their request and result.
func TestDataPlaneMethodsExistInTheBinaryTransport(t *testing.T) {
	for _, name := range []string{pluginabi.MethodDataPlaneRegister, pluginabi.MethodDataPlaneHandle} {
		key, ok := wire.Lookup(wire.Plugin, name)
		if !ok || !key.Valid() {
			t.Fatalf("Lookup(Plugin, %q) = %v, %v; want a valid key", name, key, ok)
		}
		if _, ok := binaryMethods[key]; !ok {
			t.Fatalf("%s has no record schema in binaryMethods", name)
		}
	}
}

func TestDataPlaneRoundTripsOverTheBinaryTransport(t *testing.T) {
	registerKey, _ := wire.Lookup(wire.Plugin, pluginabi.MethodDataPlaneRegister)
	handleKey, _ := wire.Lookup(wire.Plugin, pluginabi.MethodDataPlaneHandle)
	var handled rpcDataPlaneRequest
	client := testBinaryClient{fn: func(f *wire.Frame, reply func(*wire.Frame) error) error {
		switch f.Key {
		case registerKey:
			var req pluginapi.DataPlaneRegistrationRequest
			if err := decodeV2(f, &req); err != nil {
				return err
			}
			if req.BasePath != "/v1" || req.Plugin.Name != "data-plane-v2" {
				return fmt.Errorf("registration request lost its fields: %+v", req)
			}
			frame, err := encodeV2(f.Key, wire.Success, rpcDataPlaneRegistrationResponse{Routes: []pluginapi.DataPlaneRoute{
				{Method: http.MethodPost, Path: "/v1/embeddings", UpstreamPath: "/embeddings"},
			}})
			if err != nil {
				return err
			}
			return reply(frame)
		case handleKey:
			if err := decodeV2(f, &handled); err != nil {
				return err
			}
			frame, err := encodeV2(f.Key, wire.Success, pluginapi.DataPlaneResponse{
				StatusCode: http.StatusOK,
				Headers:    http.Header{"Content-Type": []string{"application/json"}},
				Body:       []byte(`{"ok":true}`),
			})
			if err != nil {
				return err
			}
			return reply(frame)
		}
		return wire.ErrInvalid
	}}
	adapter := &rpcPluginAdapter{id: "data-plane-v2", host: New(), client: client}

	registration, errRegister := adapter.RegisterDataPlane(context.Background(), pluginapi.DataPlaneRegistrationRequest{
		Plugin:   pluginapi.Metadata{Name: "data-plane-v2"},
		BasePath: "/v1",
	})
	if errRegister != nil {
		t.Fatalf("RegisterDataPlane() error = %v", errRegister)
	}
	if len(registration.Routes) != 1 || registration.Routes[0].Path != "/v1/embeddings" ||
		registration.Routes[0].UpstreamPath != "/embeddings" || registration.Routes[0].Handler == nil {
		t.Fatalf("RegisterDataPlane() = %+v; want the route bound to the adapter", registration)
	}

	response, errHandle := adapter.HandleDataPlane(context.Background(), pluginapi.DataPlaneRequest{
		Method:  http.MethodPost,
		Path:    "/v1/embeddings",
		Headers: http.Header{"Content-Type": []string{"application/json"}},
		Body:    []byte(`{"input":"x"}`),
	})
	if errHandle != nil {
		t.Fatalf("HandleDataPlane() error = %v", errHandle)
	}
	if handled.HostCallbackID == "" || handled.Method != http.MethodPost || handled.Path != "/v1/embeddings" ||
		!bytes.Equal(handled.Body, []byte(`{"input":"x"}`)) || handled.Headers.Get("Content-Type") != "application/json" {
		t.Fatalf("plugin received %+v; want the request and a live host_callback_id", handled)
	}
	if response.StatusCode != http.StatusOK || !bytes.Equal(response.Body, []byte(`{"ok":true}`)) ||
		response.Headers.Get("Content-Type") != "application/json" {
		t.Fatalf("HandleDataPlane() = %+v; want the plugin response unchanged", response)
	}
}
