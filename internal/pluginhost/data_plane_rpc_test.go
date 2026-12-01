package pluginhost

import (
	"bytes"
	"context"
	"github.com/MoeForge/moego/json"
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// TestDataPlaneRPCSchemaAndAdapter pins the public Data-Plane contract:
// the data_plane_api capability travels on the wire, plugin routes are bound
// to the adapter by RegisterDataPlane, and HandleDataPlane forwards the raw
// request body with a live host_callback_id.
func TestDataPlaneRPCSchemaAndAdapter(t *testing.T) {
	// DataPlaneRequest/DataPlaneResponse are aliases of the Management
	// request/response transport types. These assignments only compile for
	// true aliases, keeping the wire contract identical to Management.
	var _ pluginapi.DataPlaneRequest = pluginapi.ManagementRequest{}
	var _ pluginapi.DataPlaneResponse = pluginapi.ManagementResponse{}

	if pluginabi.MethodDataPlaneRegister != "data_plane.register" {
		t.Fatalf("MethodDataPlaneRegister = %q, want data_plane.register", pluginabi.MethodDataPlaneRegister)
	}
	if pluginabi.MethodDataPlaneHandle != "data_plane.handle" {
		t.Fatalf("MethodDataPlaneHandle = %q, want data_plane.handle", pluginabi.MethodDataPlaneHandle)
	}

	caps := rpcCapabilitiesFromPlugin(pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
		DataPlaneAPI: dataPlaneAPIFunc(func(context.Context, pluginapi.DataPlaneRegistrationRequest) (pluginapi.DataPlaneRegistrationResponse, error) {
			return pluginapi.DataPlaneRegistrationResponse{}, nil
		}),
	}})
	if !caps.DataPlaneAPI {
		t.Fatal("rpcCapabilitiesFromPlugin().DataPlaneAPI = false, want true")
	}
	rawCaps, errMarshalCaps := json.Marshal(caps)
	if errMarshalCaps != nil {
		t.Fatalf("Marshal(rpcCapabilities) error = %v", errMarshalCaps)
	}
	var decodedCaps map[string]any
	if errUnmarshalCaps := json.Unmarshal(rawCaps, &decodedCaps); errUnmarshalCaps != nil {
		t.Fatalf("Unmarshal(rpcCapabilities) error = %v", errUnmarshalCaps)
	}
	if decodedCaps["data_plane_api"] != true {
		t.Fatalf("data_plane_api = %#v, want true", decodedCaps["data_plane_api"])
	}

	const pluginID = "kimi-tools"
	host := New()
	var methods []string
	var registerRaw, handleRaw []byte
	client := &lifecycleTestClient{call: func(_ context.Context, method string, request []byte) ([]byte, error) {
		methods = append(methods, method)
		switch method {
		case pluginabi.MethodPluginRegister:
			return marshalRPCResult(rpcRegistration{
				SchemaVersion: pluginabi.SchemaVersion,
				Metadata: pluginapi.Metadata{
					Name:             "Kimi Tools",
					Version:          "1.0.0",
					Author:           "test",
					GitHubRepository: "https://github.com/router-for-me/CLIProxyAPI",
				},
				Capabilities: rpcCapabilities{DataPlaneAPI: true},
			})
		case pluginabi.MethodDataPlaneRegister:
			registerRaw = bytes.Clone(request)
			return marshalRPCResult(rpcDataPlaneRegistrationResponse{Routes: []pluginapi.DataPlaneRoute{
				{Method: http.MethodPost, Path: "/v1/kimi/tools"},
				{Method: http.MethodGet, Path: "/v1/kimi/tools/status"},
			}})
		case pluginabi.MethodDataPlaneHandle:
			handleRaw = bytes.Clone(request)
			var decoded rpcDataPlaneRequest
			if errUnmarshal := json.Unmarshal(request, &decoded); errUnmarshal != nil {
				return nil, errUnmarshal
			}
			if _, _, _, okCallback := host.callbackContexts.lookup(decoded.HostCallbackID); !okCallback {
				t.Errorf("data_plane.handle host_callback_id %q is not live during the plugin call", decoded.HostCallbackID)
			}
			return marshalRPCResult(pluginapi.DataPlaneResponse{
				StatusCode: http.StatusOK,
				Headers:    http.Header{"Content-Type": []string{"application/json"}},
				Body:       []byte(`{"tools":[]}`),
			})
		default:
			return marshalRPCResult(rpcEmptyResponse{})
		}
	}}

	plugin, errRegister := registerRPCPlugin(context.Background(), host, pluginID, client, pluginabi.MethodPluginRegister, nil)
	if errRegister != nil {
		t.Fatalf("registerRPCPlugin() error = %v", errRegister)
	}
	if plugin.Capabilities.DataPlaneAPI == nil {
		t.Fatal("Capabilities.DataPlaneAPI = nil, want RPC adapter")
	}

	regResp, errRegisterDataPlane := plugin.Capabilities.DataPlaneAPI.RegisterDataPlane(context.Background(), pluginapi.DataPlaneRegistrationRequest{
		Plugin:   plugin.Metadata,
		BasePath: "/v1",
	})
	if errRegisterDataPlane != nil {
		t.Fatalf("RegisterDataPlane() error = %v", errRegisterDataPlane)
	}
	if len(regResp.Routes) != 2 {
		t.Fatalf("RegisterDataPlane() routes = %d, want 2", len(regResp.Routes))
	}
	route := regResp.Routes[0]
	if route.Method != http.MethodPost || route.Path != "/v1/kimi/tools" {
		t.Fatalf("route[0] = %s %s, want POST /v1/kimi/tools", route.Method, route.Path)
	}
	for index, gotRoute := range regResp.Routes {
		if gotRoute.Handler == nil {
			t.Fatalf("route[%d].Handler = nil, want adapter-bound handler", index)
		}
	}
	if len(methods) != 2 || methods[0] != pluginabi.MethodPluginRegister || methods[1] != pluginabi.MethodDataPlaneRegister {
		t.Fatalf("RPC methods = %v, want [plugin.register data_plane.register]", methods)
	}
	var sentRegister pluginapi.DataPlaneRegistrationRequest
	if errUnmarshal := json.Unmarshal(registerRaw, &sentRegister); errUnmarshal != nil {
		t.Fatalf("Unmarshal(data_plane.register request) error = %v", errUnmarshal)
	}
	if sentRegister.BasePath != "/v1" {
		t.Fatalf("data_plane.register BasePath = %q, want /v1", sentRegister.BasePath)
	}
	if sentRegister.Plugin.Name != "Kimi Tools" {
		t.Fatalf("data_plane.register Plugin.Name = %q, want Kimi Tools", sentRegister.Plugin.Name)
	}

	body := []byte(`{"messages":[{"role":"user","content":"hi <&>"}]}`)
	resp, errHandle := route.Handler.HandleDataPlane(context.Background(), pluginapi.DataPlaneRequest{
		Method:  http.MethodPost,
		Path:    "/v1/kimi/tools",
		Headers: http.Header{"Content-Type": []string{"application/json"}},
		Body:    body,
	})
	if errHandle != nil {
		t.Fatalf("HandleDataPlane() error = %v", errHandle)
	}
	if resp.StatusCode != http.StatusOK || string(resp.Body) != `{"tools":[]}` {
		t.Fatalf("HandleDataPlane() response = %d %q, want 200 {\"tools\":[]}", resp.StatusCode, resp.Body)
	}
	if len(methods) != 3 || methods[2] != pluginabi.MethodDataPlaneHandle {
		t.Fatalf("RPC methods = %v, want data_plane.handle", methods)
	}

	var sentHandle rpcDataPlaneRequest
	if errUnmarshal := json.Unmarshal(handleRaw, &sentHandle); errUnmarshal != nil {
		t.Fatalf("Unmarshal(data_plane.handle request) error = %v", errUnmarshal)
	}
	if sentHandle.HostCallbackID == "" {
		t.Fatal("data_plane.handle host_callback_id = empty, want live callback id")
	}
	if sentHandle.Method != http.MethodPost || sentHandle.Path != "/v1/kimi/tools" {
		t.Fatalf("data_plane.handle request = %s %s, want POST /v1/kimi/tools", sentHandle.Method, sentHandle.Path)
	}
	if !bytes.Equal(sentHandle.Body, body) {
		t.Fatalf("data_plane.handle body = %q, want raw %q", sentHandle.Body, body)
	}
}

type dataPlaneAPIFunc func(context.Context, pluginapi.DataPlaneRegistrationRequest) (pluginapi.DataPlaneRegistrationResponse, error)

func (f dataPlaneAPIFunc) RegisterDataPlane(ctx context.Context, req pluginapi.DataPlaneRegistrationRequest) (pluginapi.DataPlaneRegistrationResponse, error) {
	return f(ctx, req)
}
