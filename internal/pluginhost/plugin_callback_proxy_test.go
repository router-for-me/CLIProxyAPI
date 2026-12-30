package pluginhost

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	callbackRouteDirect      = "direct"
	callbackRouteAuthProxy   = "auth-proxy"
	callbackRouteGlobalProxy = "global-proxy"
)

type callbackRouteServer struct {
	name string
	url  string
	hits atomic.Int32
}

func newCallbackRouteServer(t *testing.T, name string) *callbackRouteServer {
	t.Helper()
	route := &callbackRouteServer{name: name}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		route.hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(name))
	}))
	t.Cleanup(server.Close)
	route.url = server.URL
	return route
}

type callbackProxyRoutes struct {
	target      *callbackRouteServer
	authProxy   *callbackRouteServer
	globalProxy *callbackRouteServer
}

func newCallbackProxyRoutes(t *testing.T) *callbackProxyRoutes {
	t.Helper()
	return &callbackProxyRoutes{
		target:      newCallbackRouteServer(t, callbackRouteDirect),
		authProxy:   newCallbackRouteServer(t, callbackRouteAuthProxy),
		globalProxy: newCallbackRouteServer(t, callbackRouteGlobalProxy),
	}
}

func (r *callbackProxyRoutes) reset() {
	for _, route := range r.servers() {
		route.hits.Store(0)
	}
}

func (r *callbackProxyRoutes) servers() []*callbackRouteServer {
	return []*callbackRouteServer{r.target, r.authProxy, r.globalProxy}
}

func (r *callbackProxyRoutes) assertOnly(t *testing.T, want string, wantHits int32) {
	t.Helper()
	for _, route := range r.servers() {
		got := route.hits.Load()
		if route.name == want {
			if got != wantHits {
				t.Fatalf("route %q hits = %d, want %d", route.name, got, wantHits)
			}
			continue
		}
		if got != 0 {
			t.Fatalf("route %q hits = %d, want 0", route.name, got)
		}
	}
}

type callbackProxyCase struct {
	name           string
	authProxyURL   string
	globalProxyURL string
	want           string
}

func callbackProxyTestCases(routes *callbackProxyRoutes) []callbackProxyCase {
	return []callbackProxyCase{
		{
			name:         "credential proxy without global proxy",
			authProxyURL: routes.authProxy.url,
			want:         callbackRouteAuthProxy,
		},
		{
			name:           "credential proxy overrides global proxy",
			authProxyURL:   routes.authProxy.url,
			globalProxyURL: routes.globalProxy.url,
			want:           callbackRouteAuthProxy,
		},
		{
			name:           "global proxy fallback",
			globalProxyURL: routes.globalProxy.url,
			want:           callbackRouteGlobalProxy,
		},
		{
			name: "direct without proxies",
			want: callbackRouteDirect,
		},
		{
			name:           "direct credential overrides global proxy",
			authProxyURL:   "direct",
			globalProxyURL: routes.globalProxy.url,
			want:           callbackRouteDirect,
		},
	}
}

func newCallbackProxyTestHost(t *testing.T, authProxyURL, globalProxyURL string) (*Host, *coreauth.Auth) {
	t.Helper()
	authDir := t.TempDir()
	authPath := filepath.Join(authDir, "callback-proxy-auth.json")
	if err := os.WriteFile(authPath, []byte("{\"type\":\"test\",\"email\":\"callback-proxy@example.com\"}"), 0o600); err != nil {
		t.Fatalf("write auth file: %v", err)
	}
	auth := &coreauth.Auth{
		ID:       "callback-proxy-auth.json",
		Provider: "test-provider",
		FileName: "callback-proxy-auth.json",
		Label:    "callback-proxy@example.com",
		Status:   coreauth.StatusActive,
		ProxyURL: authProxyURL,
		Attributes: map[string]string{
			"path":   authPath,
			"source": authPath,
		},
		Metadata: map[string]any{
			"type":  "test",
			"email": "callback-proxy@example.com",
		},
	}
	auth.EnsureIndex()

	host := New()
	host.runtimeConfig = &config.Config{SDKConfig: config.SDKConfig{ProxyURL: globalProxyURL}}
	host.SetAuthManager(coreauth.NewManager(nil, nil, nil))
	if _, errRegister := host.currentAuthManager().Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	return host, auth
}

type callbackHTTPPluginClient struct {
	host      *Host
	targetURL string
}

func (c *callbackHTTPPluginClient) Shutdown() {}

func (c *callbackHTTPPluginClient) hostHTTPGet(callbackID string) (string, error) {
	request, errMarshal := json.Marshal(rpcHostHTTPRequest{
		HostCallbackID: callbackID,
		Method:         http.MethodGet,
		URL:            c.targetURL,
	})
	if errMarshal != nil {
		return "", errMarshal
	}
	rawResponse, errCall := c.host.callFromPlugin(context.Background(), pluginabi.MethodHostHTTPDo, request)
	if errCall != nil {
		return "", errCall
	}
	response, errDecode := decodeRPCEnvelope[pluginapi.HTTPResponse](rawResponse)
	if errDecode != nil {
		return "", errDecode
	}
	return string(response.Body), nil
}

func (c *callbackHTTPPluginClient) Call(ctx context.Context, method string, request []byte) ([]byte, error) {
	switch method {
	case pluginabi.MethodQuotaFetch:
		var req rpcQuotaFetchRequest
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		route, errGet := c.hostHTTPGet(req.HostCallbackID)
		if errGet != nil {
			return nil, errGet
		}
		return marshalRPCResult(pluginapi.QuotaFetchResponse{
			Subscription: &pluginapi.QuotaSubscription{Plan: route},
		})
	case pluginabi.MethodQuotaReset:
		var req rpcQuotaResetRequest
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		route, errGet := c.hostHTTPGet(req.HostCallbackID)
		if errGet != nil {
			return nil, errGet
		}
		return marshalRPCResult(pluginapi.QuotaResetResponse{Success: true, Message: route})
	case pluginabi.MethodModelForAuth:
		var req rpcAuthModelRequest
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		route, errGet := c.hostHTTPGet(req.HostCallbackID)
		if errGet != nil {
			return nil, errGet
		}
		return marshalRPCResult(pluginapi.ModelResponse{
			Provider: "test-provider",
			Models:   []pluginapi.ModelInfo{{ID: route}},
		})
	case pluginabi.MethodAuthRefresh:
		var req rpcAuthRefreshRequest
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		route, errGet := c.hostHTTPGet(req.HostCallbackID)
		if errGet != nil {
			return nil, errGet
		}
		return marshalRPCResult(pluginapi.AuthRefreshResponse{
			Auth: pluginapi.AuthData{
				Metadata: map[string]any{"type": "test", "route": route},
			},
		})
	case pluginabi.MethodExecutorHTTPRequest:
		var req rpcExecutorHTTPRequest
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		route, errGet := c.hostHTTPGet(req.HostCallbackID)
		if errGet != nil {
			return nil, errGet
		}
		return marshalRPCResult(pluginapi.ExecutorHTTPResponse{
			StatusCode: http.StatusOK,
			Body:       []byte(route),
		})
	default:
		return nil, fmt.Errorf("unexpected plugin callback method %s", method)
	}
}

func newQuotaCallbackHost(t *testing.T, routes *callbackProxyRoutes, authProxyURL, globalProxyURL string) (*Host, *coreauth.Auth) {
	t.Helper()
	host, auth := newCallbackProxyTestHost(t, authProxyURL, globalProxyURL)
	client := &callbackHTTPPluginClient{host: host, targetURL: routes.target.url}
	adapter := &rpcPluginAdapter{id: "quota-plugin", host: host, client: client}
	setHostSnapshotForTest(host, true, capabilityRecord{
		id: "quota-plugin",
		plugin: pluginapi.Plugin{
			Capabilities: pluginapi.Capabilities{
				QuotaProvider: rpcQuotaProvider{
					rpcPluginAdapter: adapter,
					identifier:       "test-provider",
				},
			},
		},
	})
	return host, auth
}

func TestQuotaFetchCallbackUsesCredentialProxy(t *testing.T) {
	routes := newCallbackProxyRoutes(t)
	for _, tc := range callbackProxyTestCases(routes) {
		t.Run(tc.name, func(t *testing.T) {
			routes.reset()
			host, auth := newQuotaCallbackHost(t, routes, tc.authProxyURL, tc.globalProxyURL)
			resp, handled, errFetch := host.FetchQuota(context.Background(), pluginapi.QuotaFetchRequest{
				Provider:  "test-provider",
				AuthIndex: auth.Index,
			})
			if errFetch != nil {
				t.Fatalf("FetchQuota() error = %v", errFetch)
			}
			if !handled {
				t.Fatal("FetchQuota() was not handled")
			}
			if resp.Subscription == nil || resp.Subscription.Plan != tc.want {
				t.Fatalf("FetchQuota() subscription = %+v, want route %q", resp.Subscription, tc.want)
			}
			routes.assertOnly(t, tc.want, 1)
		})
	}
}

func TestQuotaResetCallbackUsesCredentialProxy(t *testing.T) {
	routes := newCallbackProxyRoutes(t)
	for _, tc := range callbackProxyTestCases(routes) {
		t.Run(tc.name, func(t *testing.T) {
			routes.reset()
			host, auth := newQuotaCallbackHost(t, routes, tc.authProxyURL, tc.globalProxyURL)
			resp, handled, errReset := host.ResetQuota(context.Background(), pluginapi.QuotaResetRequest{
				Provider:  "test-provider",
				AuthIndex: auth.Index,
			})
			if errReset != nil {
				t.Fatalf("ResetQuota() error = %v", errReset)
			}
			if !handled {
				t.Fatal("ResetQuota() was not handled")
			}
			if !resp.Success || resp.Message != tc.want {
				t.Fatalf("ResetQuota() response = %+v, want route %q", resp, tc.want)
			}
			routes.assertOnly(t, tc.want, 1)
		})
	}
}

func TestModelsForAuthCallbackUsesCredentialProxy(t *testing.T) {
	routes := newCallbackProxyRoutes(t)
	for _, tc := range callbackProxyTestCases(routes) {
		t.Run(tc.name, func(t *testing.T) {
			routes.reset()
			host, auth := newCallbackProxyTestHost(t, tc.authProxyURL, tc.globalProxyURL)
			client := &callbackHTTPPluginClient{host: host, targetURL: routes.target.url}
			adapter := &rpcPluginAdapter{id: "model-plugin", host: host, client: client}
			setHostSnapshotForTest(host, true, capabilityRecord{
				id: "model-plugin",
				plugin: pluginapi.Plugin{
					Capabilities: pluginapi.Capabilities{
						ModelProvider: adapter,
						AuthProvider: rpcAuthProvider{
							rpcPluginAdapter: adapter,
							identifier:       "test-provider",
						},
					},
				},
			})
			result := host.ModelsForAuth(context.Background(), auth)
			if !result.Handled {
				t.Fatal("ModelsForAuth() was not handled")
			}
			if result.Err != nil {
				t.Fatalf("ModelsForAuth() error = %v", result.Err)
			}
			if len(result.Models) != 1 || result.Models[0].ID != tc.want {
				t.Fatalf("ModelsForAuth() models = %+v, want route %q", result.Models, tc.want)
			}
			routes.assertOnly(t, tc.want, 1)
		})
	}
}

func TestRefreshAuthCallbackUsesCredentialProxy(t *testing.T) {
	routes := newCallbackProxyRoutes(t)
	for _, tc := range callbackProxyTestCases(routes) {
		t.Run(tc.name, func(t *testing.T) {
			routes.reset()
			host, auth := newCallbackProxyTestHost(t, tc.authProxyURL, tc.globalProxyURL)
			client := &callbackHTTPPluginClient{host: host, targetURL: routes.target.url}
			adapter := &rpcPluginAdapter{id: "auth-plugin", host: host, client: client}
			setHostSnapshotForTest(host, true, capabilityRecord{
				id: "auth-plugin",
				plugin: pluginapi.Plugin{
					Capabilities: pluginapi.Capabilities{
						AuthProvider: rpcAuthProvider{
							rpcPluginAdapter: adapter,
							identifier:       "test-provider",
						},
					},
				},
			})
			refreshed, handled, errRefresh := host.RefreshAuth(context.Background(), auth.Clone())
			if errRefresh != nil {
				t.Fatalf("RefreshAuth() error = %v", errRefresh)
			}
			if !handled {
				t.Fatal("RefreshAuth() was not handled")
			}
			if refreshed == nil || refreshed.Metadata["route"] != tc.want {
				t.Fatalf("RefreshAuth() auth = %+v, want route %q", refreshed, tc.want)
			}
			routes.assertOnly(t, tc.want, 1)
		})
	}
}

func TestExecutorHTTPRequestCallbackUsesCredentialProxy(t *testing.T) {
	routes := newCallbackProxyRoutes(t)
	for _, tc := range callbackProxyTestCases(routes) {
		t.Run(tc.name, func(t *testing.T) {
			routes.reset()
			host, auth := newCallbackProxyTestHost(t, tc.authProxyURL, tc.globalProxyURL)
			client := &callbackHTTPPluginClient{host: host, targetURL: routes.target.url}
			adapter := &rpcPluginAdapter{id: "executor-plugin", host: host, client: client}
			execAdapter := newCurrentExecutorAdapterForTest(host, "executor-plugin", rpcProviderExecutor{rpcPluginAdapter: adapter}, nil, nil)
			req, errReq := http.NewRequestWithContext(context.Background(), http.MethodGet, routes.target.url, nil)
			if errReq != nil {
				t.Fatalf("http.NewRequest() error = %v", errReq)
			}
			resp, errHTTP := execAdapter.HttpRequest(context.Background(), auth, req)
			if errHTTP != nil {
				t.Fatalf("HttpRequest() error = %v", errHTTP)
			}
			body, errRead := io.ReadAll(resp.Body)
			if errClose := resp.Body.Close(); errClose != nil {
				t.Fatalf("close response body: %v", errClose)
			}
			if errRead != nil {
				t.Fatalf("read response body: %v", errRead)
			}
			if string(body) != tc.want {
				t.Fatalf("HttpRequest() body = %q, want route %q", string(body), tc.want)
			}
			routes.assertOnly(t, tc.want, 1)
		})
	}
}

func TestHostHTTPCallbackOAuthSessionProxyStillWins(t *testing.T) {
	routes := newCallbackProxyRoutes(t)
	host, auth := newCallbackProxyTestHost(t, routes.authProxy.url, routes.globalProxy.url)
	client := &callbackHTTPPluginClient{host: host, targetURL: routes.target.url}
	adapter := &rpcPluginAdapter{id: "oauth-plugin", host: host, client: client}
	setHostSnapshotForTest(host, true, capabilityRecord{
		id: "oauth-plugin",
		plugin: pluginapi.Plugin{
			Capabilities: pluginapi.Capabilities{
				QuotaProvider: rpcQuotaProvider{
					rpcPluginAdapter: adapter,
					identifier:       "test-provider",
				},
			},
		},
	})

	ctx := WithOAuthProxyURL(context.Background(), routes.globalProxy.url)
	resp, handled, errFetch := host.FetchQuota(withCallbackAuth(ctx, auth), pluginapi.QuotaFetchRequest{
		Provider:  "test-provider",
		AuthIndex: auth.Index,
	})
	if errFetch != nil {
		t.Fatalf("FetchQuota() error = %v", errFetch)
	}
	if !handled {
		t.Fatal("FetchQuota() was not handled")
	}
	if resp.Subscription == nil || resp.Subscription.Plan != callbackRouteGlobalProxy {
		t.Fatalf("FetchQuota() subscription = %+v, want oauth session route %q", resp.Subscription, callbackRouteGlobalProxy)
	}
	routes.assertOnly(t, callbackRouteGlobalProxy, 1)
}

func TestHostHTTPStreamCallbackUsesCredentialProxy(t *testing.T) {
	routes := newCallbackProxyRoutes(t)
	for _, tc := range callbackProxyTestCases(routes) {
		t.Run(tc.name, func(t *testing.T) {
			routes.reset()
			host, auth := newCallbackProxyTestHost(t, tc.authProxyURL, tc.globalProxyURL)
			callbackID, closeCallback := host.openCallbackContext(withCallbackAuth(context.Background(), auth))
			defer closeCallback()

			rawReq, errMarshal := json.Marshal(rpcHostHTTPRequest{
				HostCallbackID: callbackID,
				Method:         http.MethodGet,
				URL:            routes.target.url,
			})
			if errMarshal != nil {
				t.Fatalf("marshal stream request: %v", errMarshal)
			}
			rawResp, errCall := host.callFromPlugin(context.Background(), pluginabi.MethodHostHTTPDoStream, rawReq)
			if errCall != nil {
				t.Fatalf("callFromPlugin(do_stream) error = %v", errCall)
			}
			resp, errDecode := decodeRPCEnvelope[rpcHostHTTPStreamResponse](rawResp)
			if errDecode != nil {
				t.Fatalf("decode stream response: %v", errDecode)
			}
			if resp.StreamID == "" {
				t.Fatalf("stream id is empty: %+v", resp)
			}
			defer func() {
				closeReq, errMarshalClose := json.Marshal(rpcHostHTTPStreamCloseRequest{StreamID: resp.StreamID})
				if errMarshalClose == nil {
					_, _ = host.callFromPlugin(context.Background(), pluginabi.MethodHostHTTPStreamClose, closeReq)
				}
			}()

			readReq, errMarshalRead := json.Marshal(rpcHostHTTPStreamReadRequest{StreamID: resp.StreamID})
			if errMarshalRead != nil {
				t.Fatalf("marshal read request: %v", errMarshalRead)
			}
			var body []byte
			for {
				rawRead, errRead := host.callFromPlugin(context.Background(), pluginabi.MethodHostHTTPStreamRead, readReq)
				if errRead != nil {
					t.Fatalf("callFromPlugin(stream_read) error = %v", errRead)
				}
				chunk, errDecodeChunk := decodeRPCEnvelope[rpcHostHTTPStreamReadResponse](rawRead)
				if errDecodeChunk != nil {
					t.Fatalf("decode stream chunk: %v", errDecodeChunk)
				}
				if chunk.Error != "" {
					t.Fatalf("stream chunk error = %q", chunk.Error)
				}
				body = append(body, chunk.Payload...)
				if chunk.Done {
					break
				}
			}
			if string(body) != tc.want {
				t.Fatalf("stream body = %q, want route %q", string(body), tc.want)
			}
			routes.assertOnly(t, tc.want, 1)
		})
	}
}
