package pluginhost

import (
	"context"
	"fmt"
	"github.com/MoeForge/moego/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// dataPlaneUpstreamCapture records what host.model.execute handed to the
// model executor for one data-plane request.
type dataPlaneUpstreamCapture struct {
	calls  int
	stream bool
	req    handlers.ModelExecutionRequest
}

func newDataPlaneUpstreamHost(t *testing.T, route pluginapi.DataPlaneRoute, modelReq pluginapi.HostModelExecutionRequest) (*Host, *dataPlaneUpstreamCapture) {
	t.Helper()
	const pluginID = "embed-rerank"
	host := New()
	capture := &dataPlaneUpstreamCapture{}
	host.SetModelExecutor(&fakeHostModelExecutor{
		executeModel: func(_ context.Context, req handlers.ModelExecutionRequest) (handlers.ModelExecutionResponse, *interfaces.ErrorMessage) {
			capture.calls++
			capture.req = req
			return handlers.ModelExecutionResponse{StatusCode: http.StatusOK, Body: []byte(`{"ok":true}`)}, nil
		},
		executeModelStream: func(_ context.Context, req handlers.ModelExecutionRequest) (handlers.ModelExecutionStream, *interfaces.ErrorMessage) {
			capture.calls++
			capture.stream = true
			capture.req = req
			chunks := make(chan handlers.ModelExecutionChunk)
			close(chunks)
			return handlers.ModelExecutionStream{StatusCode: http.StatusOK, Chunks: chunks}, nil
		},
	})
	client := &lifecycleTestClient{call: func(ctx context.Context, method string, request []byte) ([]byte, error) {
		switch method {
		case pluginabi.MethodDataPlaneRegister:
			return marshalRPCResult(rpcDataPlaneRegistrationResponse{Routes: []pluginapi.DataPlaneRoute{route}})
		case pluginabi.MethodDataPlaneHandle:
			var decoded rpcDataPlaneRequest
			if errUnmarshal := json.Unmarshal(request, &decoded); errUnmarshal != nil {
				return nil, errUnmarshal
			}
			callMethod := pluginabi.MethodHostModelExecute
			if modelReq.Stream {
				callMethod = pluginabi.MethodHostModelExecuteStream
			}
			rawModelReq, errMarshal := json.Marshal(rpcHostModelExecutionRequest{
				HostModelExecutionRequest: modelReq,
				HostCallbackID:            decoded.HostCallbackID,
			})
			if errMarshal != nil {
				return nil, errMarshal
			}
			if _, errCall := host.callFromPlugin(ctx, callMethod, rawModelReq); errCall != nil {
				return nil, fmt.Errorf("%s: %w", callMethod, errCall)
			}
			return marshalRPCResult(pluginapi.DataPlaneResponse{StatusCode: http.StatusOK})
		default:
			return marshalRPCResult(rpcEmptyResponse{})
		}
	}}
	adapter := &rpcPluginAdapter{id: pluginID, host: host, client: client}
	setHostSnapshotForTest(host, true, capabilityRecord{
		id:       pluginID,
		priority: 5,
		meta:     pluginapi.Metadata{Name: pluginID},
		plugin:   pluginapi.Plugin{Capabilities: pluginapi.Capabilities{DataPlaneAPI: adapter}},
	})
	host.RegisterDataPlaneRoutes(context.Background(), nil)
	if !host.HasDataPlaneRoute(route.Method, route.Path) {
		t.Fatalf("data-plane route %s %s was not registered", route.Method, route.Path)
	}
	return host, capture
}

func serveDataPlaneForUpstreamTest(t *testing.T, host *Host, method, path string) {
	t.Helper()
	rec := httptest.NewRecorder()
	if !host.ServeDataPlaneHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(`{"model":"m"}`))) {
		t.Fatal("ServeDataPlaneHTTP() = false, want true")
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("data-plane status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
}

func TestDataPlaneUpstreamPathReachesHostModelExecute(t *testing.T) {
	baseModelReq := pluginapi.HostModelExecutionRequest{EntryProtocol: "openai", ExitProtocol: "openai", Model: "m", Body: []byte(`{"model":"m"}`)}

	t.Run("declared upstream path for arbitrary public path", func(t *testing.T) {
		host, capture := newDataPlaneUpstreamHost(t,
			pluginapi.DataPlaneRoute{Method: http.MethodPost, Path: "/custom/path", UpstreamPath: "/v2/infer"},
			baseModelReq)
		serveDataPlaneForUpstreamTest(t, host, http.MethodPost, "/custom/path")
		if capture.calls != 1 {
			t.Fatalf("model executor calls = %d, want 1", capture.calls)
		}
		if capture.req.UpstreamPath != "/v2/infer" {
			t.Fatalf("UpstreamPath = %q, want /v2/infer", capture.req.UpstreamPath)
		}
	})

	t.Run("streaming sibling carries the declared upstream path", func(t *testing.T) {
		streamReq := baseModelReq
		streamReq.Stream = true
		host, capture := newDataPlaneUpstreamHost(t,
			pluginapi.DataPlaneRoute{Method: http.MethodPost, Path: "/custom/path", UpstreamPath: "/v2/infer"},
			streamReq)
		serveDataPlaneForUpstreamTest(t, host, http.MethodPost, "/custom/path")
		if !capture.stream || capture.req.UpstreamPath != "/v2/infer" {
			t.Fatalf("stream=%v UpstreamPath = %q, want stream /v2/infer", capture.stream, capture.req.UpstreamPath)
		}
	})

	t.Run("empty upstream path falls back to stripping v1", func(t *testing.T) {
		host, capture := newDataPlaneUpstreamHost(t,
			pluginapi.DataPlaneRoute{Method: http.MethodPost, Path: "/v1/embeddings"},
			baseModelReq)
		serveDataPlaneForUpstreamTest(t, host, http.MethodPost, "/v1/embeddings")
		if capture.req.UpstreamPath != "/embeddings" {
			t.Fatalf("UpstreamPath = %q, want /embeddings", capture.req.UpstreamPath)
		}
	})

	t.Run("declared route value stays authoritative over plugin Path", func(t *testing.T) {
		override := baseModelReq
		override.Path = "/v1/embeddings"
		host, capture := newDataPlaneUpstreamHost(t,
			pluginapi.DataPlaneRoute{Method: http.MethodPost, Path: "/custom/path", UpstreamPath: "/v2/infer"},
			override)
		serveDataPlaneForUpstreamTest(t, host, http.MethodPost, "/custom/path")
		if capture.req.UpstreamPath != "/v2/infer" {
			t.Fatalf("UpstreamPath = %q, want /v2/infer (declared route value must win)", capture.req.UpstreamPath)
		}
		if capture.req.Path != "/v1/embeddings" {
			t.Fatalf("Path = %q, want /v1/embeddings (request-path plumbing must stay intact)", capture.req.Path)
		}
	})

	t.Run("legacy plugin sending path cannot double the v1 prefix", func(t *testing.T) {
		legacy := baseModelReq
		legacy.Path = "/v1/embeddings"
		host, capture := newDataPlaneUpstreamHost(t,
			pluginapi.DataPlaneRoute{Method: http.MethodPost, Path: "/v1/embeddings"},
			legacy)
		serveDataPlaneForUpstreamTest(t, host, http.MethodPost, "/v1/embeddings")
		if capture.req.UpstreamPath != "/embeddings" {
			t.Fatalf("UpstreamPath = %q, want /embeddings (no /v1 doubling)", capture.req.UpstreamPath)
		}
	})
}

func TestNativeHostModelExecuteNeverCarriesUpstreamPath(t *testing.T) {
	for _, path := range []string{"", "/v1/embeddings", "/backend-api/codex/responses"} {
		host := New()
		var got handlers.ModelExecutionRequest
		calls := 0
		host.SetModelExecutor(&fakeHostModelExecutor{
			executeModel: func(_ context.Context, req handlers.ModelExecutionRequest) (handlers.ModelExecutionResponse, *interfaces.ErrorMessage) {
				calls++
				got = req
				return handlers.ModelExecutionResponse{StatusCode: http.StatusOK}, nil
			},
		})
		raw, errMarshal := json.Marshal(rpcHostModelExecutionRequest{HostModelExecutionRequest: pluginapi.HostModelExecutionRequest{
			EntryProtocol: "openai", ExitProtocol: "openai", Model: "m", Path: path, Body: []byte(`{}`),
		}})
		if errMarshal != nil {
			t.Fatalf("marshal: %v", errMarshal)
		}
		if _, errCall := host.callFromPlugin(context.Background(), pluginabi.MethodHostModelExecute, raw); errCall != nil {
			t.Fatalf("host.model.execute(%q) error = %v", path, errCall)
		}
		if calls != 1 {
			t.Fatalf("executor calls = %d, want 1", calls)
		}
		if got.UpstreamPath != "" {
			t.Fatalf("path %q outside a data-plane request carried UpstreamPath %q", path, got.UpstreamPath)
		}
	}
}
