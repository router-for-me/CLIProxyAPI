package pluginhost

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"go.yaml.in/yaml/v4"
)

type testSymbolLoader struct {
	openCalls int
	lookups   map[string]*testSymbolLookup
}

func newTestSymbolLoader() *testSymbolLoader {
	return &testSymbolLoader{lookups: make(map[string]*testSymbolLookup)}
}

func (l *testSymbolLoader) Open(file pluginFile, host *Host) (pluginClient, error) {
	l.openCalls++
	lookup := l.lookups[file.ID]
	if lookup == nil {
		return nil, fmt.Errorf("missing test plugin for %s", file.Path)
	}
	return lookup, nil
}

type testSymbolLookup struct {
	plugin              *testPlugin
	active              pluginapi.Plugin
	shutdownCalls       int
	registerOverride    func([]byte) pluginapi.Plugin
	reconfigureOverride func([]byte) pluginapi.Plugin
	schemaVersion       uint32
	lastLifecycle       rpcLifecycleRequest
	onCall              func(method string, request []byte)
}

func newTestSymbolLookup(plugin *testPlugin) *testSymbolLookup {
	return &testSymbolLookup{plugin: plugin}
}

func (l *testSymbolLookup) Call(ctx context.Context, method string, request []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if l.onCall != nil {
		l.onCall(method, request)
	}
	switch method {
	case pluginabi.MethodPluginRegister:
		return l.callLifecycle(request, false)
	case pluginabi.MethodPluginQuiesce:
		return marshalRPCError("unknown_method", "unknown method "+method), nil
	case pluginabi.MethodPluginReconfigure:
		return l.callLifecycle(request, true)
	case pluginabi.MethodExecutorIdentifier:
		if l.active.Capabilities.Executor == nil {
			return nil, fmt.Errorf("missing executor")
		}
		return marshalRPCResult(rpcIdentifierResponse{Identifier: l.active.Capabilities.Executor.Identifier()})
	case pluginabi.MethodThinkingIdentifier:
		if l.active.Capabilities.ThinkingApplier == nil {
			return nil, fmt.Errorf("missing thinking applier")
		}
		return marshalRPCResult(rpcIdentifierResponse{Identifier: l.active.Capabilities.ThinkingApplier.Identifier()})
	case pluginabi.MethodThinkingApply:
		var req pluginapi.ThinkingApplyRequest
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		resp, errApply := l.active.Capabilities.ThinkingApplier.ApplyThinking(ctx, req)
		if errApply != nil {
			return nil, errApply
		}
		return marshalRPCResult(resp)
	case pluginabi.MethodRequestInterceptBefore:
		if l.active.Capabilities.RequestInterceptor == nil {
			return nil, fmt.Errorf("missing request interceptor")
		}
		var req pluginapi.RequestInterceptRequest
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		resp, errIntercept := l.active.Capabilities.RequestInterceptor.InterceptRequestBeforeAuth(ctx, req)
		if errIntercept != nil {
			return nil, errIntercept
		}
		return marshalRPCResult(resp)
	case pluginabi.MethodRequestInterceptAfter:
		if l.active.Capabilities.RequestInterceptor == nil {
			return nil, fmt.Errorf("missing request interceptor")
		}
		var req pluginapi.RequestInterceptRequest
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		resp, errIntercept := l.active.Capabilities.RequestInterceptor.InterceptRequestAfterAuth(ctx, req)
		if errIntercept != nil {
			return nil, errIntercept
		}
		return marshalRPCResult(resp)
	case pluginabi.MethodRequestPatchBodyBefore:
		patcher := requestRecordBodyPatcher(capabilityRecord{plugin: l.active}, true)
		if patcher == nil {
			return nil, fmt.Errorf("missing request body patcher before")
		}
		resp, errPatch := patcher.PatchRequestBody(ctx, request)
		if errPatch != nil {
			return nil, errPatch
		}
		return marshalRPCResult(resp)
	case pluginabi.MethodRequestPatchBodyAfter:
		patcher := requestRecordBodyPatcher(capabilityRecord{plugin: l.active}, false)
		if patcher == nil {
			return nil, fmt.Errorf("missing request body patcher after")
		}
		resp, errPatch := patcher.PatchRequestBody(ctx, request)
		if errPatch != nil {
			return nil, errPatch
		}
		return marshalRPCResult(resp)
	case pluginabi.MethodRequestComplete:
		if l.active.Capabilities.RequestLifecyclePlugin == nil {
			return nil, fmt.Errorf("missing request lifecycle plugin")
		}
		var req pluginapi.RequestCompletion
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		if errComplete := l.active.Capabilities.RequestLifecyclePlugin.HandleRequestComplete(ctx, req); errComplete != nil {
			return nil, errComplete
		}
		return marshalRPCResult(rpcEmptyResponse{})
	case pluginabi.MethodResponseInterceptAfter:
		if l.active.Capabilities.ResponseInterceptor == nil {
			return nil, fmt.Errorf("missing response interceptor")
		}
		var req pluginapi.ResponseInterceptRequest
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		resp, errIntercept := l.active.Capabilities.ResponseInterceptor.InterceptResponse(ctx, req)
		if errIntercept != nil {
			return nil, errIntercept
		}
		return marshalRPCResult(resp)
	case pluginabi.MethodResponseInterceptStreamChunk:
		if l.active.Capabilities.StreamChunkInterceptor == nil {
			return nil, fmt.Errorf("missing stream chunk interceptor")
		}
		var req pluginapi.StreamChunkInterceptRequest
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		resp, errIntercept := l.active.Capabilities.StreamChunkInterceptor.InterceptStreamChunk(ctx, req)
		if errIntercept != nil {
			return nil, errIntercept
		}
		return marshalRPCResult(resp)
	case pluginabi.MethodAuthIdentifier:
		if l.active.Capabilities.AuthProvider == nil && len(l.active.Capabilities.AuthProviders) == 0 {
			return nil, fmt.Errorf("missing auth provider")
		}
		var primary string
		var identifiers []string
		var entries []rpcAuthProviderEntry
		if l.active.Capabilities.AuthProvider != nil {
			primary = l.active.Capabilities.AuthProvider.Identifier()
			if multi, okMulti := l.active.Capabilities.AuthProvider.(interface{ Identifiers() []string }); okMulti {
				identifiers = append(identifiers, multi.Identifiers()...)
			}
			if withEntries, okEntries := l.active.Capabilities.AuthProvider.(interface {
				AuthEntries() []pluginapi.AuthProviderEntry
			}); okEntries {
				for _, entry := range withEntries.AuthEntries() {
					entries = append(entries, rpcAuthProviderEntry{
						Identifier: entry.Identifier,
						Name:       entry.Name,
						Logo:       entry.Logo,
					})
				}
			}
		}
		for _, prov := range l.active.Capabilities.AuthProviders {
			if prov == nil {
				continue
			}
			if primary == "" {
				primary = prov.Identifier()
			}
			if id := prov.Identifier(); id != "" {
				identifiers = append(identifiers, id)
			}
			if multi, okMulti := prov.(interface{ Identifiers() []string }); okMulti {
				identifiers = append(identifiers, multi.Identifiers()...)
			}
			if withEntries, okEntries := prov.(interface {
				AuthEntries() []pluginapi.AuthProviderEntry
			}); okEntries {
				for _, entry := range withEntries.AuthEntries() {
					entries = append(entries, rpcAuthProviderEntry{
						Identifier: entry.Identifier,
						Name:       entry.Name,
						Logo:       entry.Logo,
					})
				}
			}
		}
		return marshalRPCResult(rpcIdentifierResponse{Identifier: primary, Identifiers: identifiers, Entries: entries})
	case pluginabi.MethodAuthLoginStart:
		if l.active.Capabilities.AuthProvider == nil {
			return nil, fmt.Errorf("missing auth provider")
		}
		var req pluginapi.AuthLoginStartRequest
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		resp, errStart := l.active.Capabilities.AuthProvider.StartLogin(ctx, req)
		if errStart != nil {
			return nil, errStart
		}
		return marshalRPCResult(resp)
	case pluginabi.MethodFrontendAuthIdentifier:
		if l.active.Capabilities.FrontendAuthProvider == nil {
			return nil, fmt.Errorf("missing frontend auth provider")
		}
		return marshalRPCResult(rpcIdentifierResponse{Identifier: l.active.Capabilities.FrontendAuthProvider.Identifier()})
	case pluginabi.MethodFrontendAuthAuthenticate:
		if l.active.Capabilities.FrontendAuthProvider == nil {
			return nil, fmt.Errorf("missing frontend auth provider")
		}
		var req pluginapi.FrontendAuthRequest
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		resp, errAuth := l.active.Capabilities.FrontendAuthProvider.Authenticate(ctx, req)
		if errAuth != nil {
			return nil, errAuth
		}
		return marshalRPCResult(resp)
	case pluginabi.MethodSchedulerPick:
		scheduler := l.active.Capabilities.Scheduler
		if scheduler == nil {
			scheduler = l.active.Capabilities.SessionBindingAdvisor
		}
		if scheduler == nil {
			return nil, fmt.Errorf("missing scheduler")
		}
		var req pluginapi.SchedulerPickRequest
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		resp, errPick := scheduler.Pick(ctx, req)
		if errPick != nil {
			return nil, errPick
		}
		return marshalRPCResult(resp)
	case pluginabi.MethodSchedulerContinuity:
		if l.active.Capabilities.SchedulerContinuity == nil {
			return nil, fmt.Errorf("missing scheduler continuity")
		}
		var req pluginapi.SchedulerContinuityRequest
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		resp, errEval := l.active.Capabilities.SchedulerContinuity.Continuity(ctx, req)
		if errEval != nil {
			return nil, errEval
		}
		return marshalRPCResult(resp)
	case pluginabi.MethodSessionBindingOutcome:
		if l.active.Capabilities.SessionBindingOutcomeObserver == nil {
			return nil, fmt.Errorf("missing session binding outcome observer")
		}
		var event pluginapi.SessionBindingOutcomeEvent
		if errUnmarshal := json.Unmarshal(request, &event); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		if errObserve := l.active.Capabilities.SessionBindingOutcomeObserver.ObserveSessionBindingOutcome(ctx, event); errObserve != nil {
			return nil, errObserve
		}
		return marshalRPCResult(rpcEmptyResponse{})
	case pluginabi.MethodSessionBindingRestoreLookup:
		if l.active.Capabilities.SessionBindingRestorer == nil {
			return nil, fmt.Errorf("missing session binding restorer")
		}
		var req pluginapi.SessionBindingRestoreLookupRequest
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		resp, errLookup := l.active.Capabilities.SessionBindingRestorer.LookupSessionBindingRestore(ctx, req)
		if errLookup != nil {
			return nil, errLookup
		}
		return marshalRPCResult(resp)
	case pluginabi.MethodSessionBindingRestoreEvent:
		if l.active.Capabilities.SessionBindingRestorer == nil {
			return nil, fmt.Errorf("missing session binding restorer")
		}
		var event pluginapi.SessionBindingRestoreEvent
		if errUnmarshal := json.Unmarshal(request, &event); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		if errObserve := l.active.Capabilities.SessionBindingRestorer.ObserveSessionBindingRestore(ctx, event); errObserve != nil {
			return nil, errObserve
		}
		return marshalRPCResult(rpcEmptyResponse{})
	case pluginabi.MethodSessionBindingRestoreRelease:
		if l.active.Capabilities.SessionBindingRestorer == nil {
			return nil, fmt.Errorf("missing session binding restorer")
		}
		var event pluginapi.SessionBindingRestoreReleaseEvent
		if errUnmarshal := json.Unmarshal(request, &event); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		if errRelease := l.active.Capabilities.SessionBindingRestorer.ReleaseSessionBindingRestore(ctx, event); errRelease != nil {
			return nil, errRelease
		}
		return marshalRPCResult(rpcEmptyResponse{})
	case pluginabi.MethodModelRoute:
		if l.active.Capabilities.ModelRouter == nil {
			return nil, fmt.Errorf("missing model router")
		}
		var req pluginapi.ModelRouteRequest
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		resp, errRoute := l.active.Capabilities.ModelRouter.RouteModel(ctx, req)
		if errRoute != nil {
			return nil, errRoute
		}
		return marshalRPCResult(resp)
	case pluginabi.MethodUsageHandle:
		if l.active.Capabilities.UsagePlugin == nil {
			return marshalRPCResult(rpcEmptyResponse{})
		}
		var record pluginapi.UsageRecord
		if errUnmarshal := json.Unmarshal(request, &record); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		l.active.Capabilities.UsagePlugin.HandleUsage(ctx, record)
		return marshalRPCResult(rpcEmptyResponse{})
	case pluginabi.MethodQuotaIdentifier:
		if l.active.Capabilities.QuotaProvider == nil {
			return nil, fmt.Errorf("missing quota provider")
		}
		return marshalRPCResult(rpcIdentifierResponse{Identifier: l.active.Capabilities.QuotaProvider.Identifier()})
	case pluginabi.MethodQuotaDescribe:
		if l.active.Capabilities.QuotaProvider == nil {
			return nil, fmt.Errorf("missing quota provider")
		}
		var req pluginapi.QuotaDescribeRequest
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		resp, errDescribe := l.active.Capabilities.QuotaProvider.DescribeQuota(ctx, req)
		if errDescribe != nil {
			return nil, errDescribe
		}
		return marshalRPCResult(resp)
	case pluginabi.MethodQuotaFetch:
		if l.active.Capabilities.QuotaProvider == nil {
			return nil, fmt.Errorf("missing quota provider")
		}
		var req rpcQuotaFetchRequest
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		resp, errFetch := l.active.Capabilities.QuotaProvider.FetchQuota(ctx, req.QuotaFetchRequest)
		if errFetch != nil {
			return nil, errFetch
		}
		return marshalRPCResult(resp)
	case pluginabi.MethodQuotaReset:
		if l.active.Capabilities.QuotaProvider == nil {
			return nil, fmt.Errorf("missing quota provider")
		}
		var req rpcQuotaResetRequest
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		resp, errReset := l.active.Capabilities.QuotaProvider.ResetQuota(ctx, req.QuotaResetRequest)
		if errReset != nil {
			return nil, errReset
		}
		return marshalRPCResult(resp)
	case pluginabi.MethodCompactionCompact:
		if l.active.Capabilities.CompactionProvider == nil {
			return nil, fmt.Errorf("missing compaction provider")
		}
		var req rpcCompactionRequest
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		resp, errCompact := l.active.Capabilities.CompactionProvider.Compact(ctx, req.CompactionRequest)
		if errCompact != nil {
			return nil, errCompact
		}
		return marshalRPCResult(resp)
	case pluginabi.MethodCompactionSeal:
		if l.active.Capabilities.CompactionProvider == nil {
			return nil, fmt.Errorf("missing compaction provider")
		}
		var req rpcCompactionSealRequest
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		resp, errSeal := l.active.Capabilities.CompactionProvider.SealCompaction(ctx, req.CompactionSealRequest)
		if errSeal != nil {
			return nil, errSeal
		}
		return marshalRPCResult(resp)
	case pluginabi.MethodCompactionExpand:
		if l.active.Capabilities.CompactionProvider == nil {
			return nil, fmt.Errorf("missing compaction provider")
		}
		var req rpcCompactionExpandRequest
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		resp, errExpand := l.active.Capabilities.CompactionProvider.ExpandCompaction(ctx, req.CompactionExpandRequest)
		if errExpand != nil {
			return nil, errExpand
		}
		return marshalRPCResult(resp)
	case pluginabi.MethodManagementRegister:
		if l.active.Capabilities.ManagementAPI == nil {
			return nil, fmt.Errorf("missing management api")
		}
		var req pluginapi.ManagementRegistrationRequest
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		resp, errRegister := l.active.Capabilities.ManagementAPI.RegisterManagement(ctx, req)
		if errRegister != nil {
			return nil, errRegister
		}
		wire := rpcManagementRegistrationResponse{
			Routes:    make([]pluginapi.ManagementRoute, len(resp.Routes)),
			Resources: make([]pluginapi.ResourceRoute, len(resp.Resources)),
		}
		for i, route := range resp.Routes {
			route.Handler = nil
			wire.Routes[i] = route
		}
		for i, resource := range resp.Resources {
			resource.Handler = nil
			wire.Resources[i] = resource
		}
		return marshalRPCResult(wire)
	case pluginabi.MethodManagementHandle:
		if l.active.Capabilities.ManagementAPI == nil {
			return nil, fmt.Errorf("missing management api")
		}
		var req rpcManagementRequest
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		regResp, errRegister := l.active.Capabilities.ManagementAPI.RegisterManagement(ctx, pluginapi.ManagementRegistrationRequest{
			BasePath:         managementBasePath,
			ResourceBasePath: resourcePluginBasePath,
		})
		if errRegister != nil {
			return nil, errRegister
		}
		for _, route := range regResp.Routes {
			method, path, okRoute := normalizeManagementRoute(route)
			if okRoute && strings.EqualFold(method, req.Method) && path == req.Path && route.Handler != nil {
				resp, errHandle := route.Handler.HandleManagement(ctx, req.ManagementRequest)
				if errHandle != nil {
					return nil, errHandle
				}
				return marshalRPCResult(resp)
			}
		}
		return nil, fmt.Errorf("missing test management route %s %s", req.Method, req.Path)
	default:
		return nil, fmt.Errorf("missing test method %s", method)
	}
}

func (l *testSymbolLookup) Shutdown() {
	l.shutdownCalls++
}

func (l *testSymbolLookup) callLifecycle(request []byte, reload bool) ([]byte, error) {
	var req rpcLifecycleRequest
	if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	l.lastLifecycle = req
	var plugin pluginapi.Plugin
	if reload {
		if l.reconfigureOverride != nil {
			plugin = l.reconfigureOverride(req.ConfigYAML)
		} else {
			plugin = l.plugin.Reconfigure(req.ConfigYAML)
		}
	} else {
		if l.registerOverride != nil {
			plugin = l.registerOverride(req.ConfigYAML)
		} else {
			plugin = l.plugin.Register(req.ConfigYAML)
		}
	}
	l.active = plugin
	schemaVersion := l.schemaVersion
	if schemaVersion == 0 {
		schemaVersion = pluginabi.SchemaVersion
	}
	return marshalRPCResult(rpcRegistration{
		SchemaVersion: schemaVersion,
		Metadata:      plugin.Metadata,
		Capabilities:  rpcCapabilitiesFromPlugin(plugin),
	})
}

type testPlugin struct {
	registerCalls     int
	reconfigureCalls  int
	registerResult    pluginapi.Plugin
	reconfigureResult pluginapi.Plugin
	panicOnRegister   bool
	panicOnReload     bool
}

func (p *testPlugin) Register([]byte) pluginapi.Plugin {
	p.registerCalls++
	if p.panicOnRegister {
		panic("register panic")
	}
	return p.registerResult
}

func (p *testPlugin) Reconfigure([]byte) pluginapi.Plugin {
	p.reconfigureCalls++
	if p.panicOnReload {
		panic("reconfigure panic")
	}
	return p.reconfigureResult
}

func validTestPlugin(name string) pluginapi.Plugin {
	return pluginapi.Plugin{
		Metadata: pluginapi.Metadata{
			Name:             name,
			Version:          "1.0.0",
			Author:           "test",
			GitHubRepository: "https://github.com/router-for-me/CLIProxyAPI",
		},
		Capabilities: pluginapi.Capabilities{
			UsagePlugin: testUsageCapability{},
		},
	}
}

type testUsageCapability struct{}

func (testUsageCapability) HandleUsage(ctx context.Context, record pluginapi.UsageRecord) {}

type requestLifecyclePluginFunc func(context.Context, pluginapi.RequestCompletion)

func (f requestLifecyclePluginFunc) HandleRequestComplete(ctx context.Context, completion pluginapi.RequestCompletion) error {
	f(ctx, completion)
	return nil
}

type testThinkingCapability struct {
	provider string
}

func (c testThinkingCapability) Identifier() string {
	return c.provider
}

func (c testThinkingCapability) ApplyThinking(ctx context.Context, req pluginapi.ThinkingApplyRequest) (pluginapi.PayloadResponse, error) {
	var payload map[string]any
	if errUnmarshal := json.Unmarshal(req.Body, &payload); errUnmarshal != nil {
		return pluginapi.PayloadResponse{}, errUnmarshal
	}
	payload["plugin"] = c.provider
	payload["thinking_budget"] = req.Config.Budget
	out, errMarshal := json.Marshal(payload)
	if errMarshal != nil {
		return pluginapi.PayloadResponse{}, errMarshal
	}
	return pluginapi.PayloadResponse{Body: out}, nil
}

type requestInterceptorFunc func(context.Context, pluginapi.RequestInterceptRequest) (pluginapi.RequestInterceptResponse, error)

func (f requestInterceptorFunc) InterceptRequestBeforeAuth(ctx context.Context, req pluginapi.RequestInterceptRequest) (pluginapi.RequestInterceptResponse, error) {
	if f == nil {
		return pluginapi.RequestInterceptResponse{}, fmt.Errorf("missing request interceptor callback")
	}
	return f(ctx, req)
}

func (f requestInterceptorFunc) InterceptRequestAfterAuth(ctx context.Context, req pluginapi.RequestInterceptRequest) (pluginapi.RequestInterceptResponse, error) {
	if f == nil {
		return pluginapi.RequestInterceptResponse{}, fmt.Errorf("missing request interceptor callback")
	}
	return f(ctx, req)
}

type schedulerFunc func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error)

func (f schedulerFunc) Pick(ctx context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
	if f == nil {
		return pluginapi.SchedulerPickResponse{}, fmt.Errorf("missing scheduler callback")
	}
	return f(ctx, req)
}

type modelRouterFunc func(context.Context, pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, error)

func (f modelRouterFunc) RouteModel(ctx context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, error) {
	if f == nil {
		return pluginapi.ModelRouteResponse{}, fmt.Errorf("missing model router callback")
	}
	return f(ctx, req)
}

type responseInterceptorFunc struct {
	interceptResponse    func(context.Context, pluginapi.ResponseInterceptRequest) (pluginapi.ResponseInterceptResponse, error)
	interceptStreamChunk func(context.Context, pluginapi.StreamChunkInterceptRequest) (pluginapi.StreamChunkInterceptResponse, error)
}

func (f responseInterceptorFunc) InterceptResponse(ctx context.Context, req pluginapi.ResponseInterceptRequest) (pluginapi.ResponseInterceptResponse, error) {
	if f.interceptResponse == nil {
		return pluginapi.ResponseInterceptResponse{}, fmt.Errorf("missing response interceptor callback")
	}
	return f.interceptResponse(ctx, req)
}

func (f responseInterceptorFunc) InterceptStreamChunk(ctx context.Context, req pluginapi.StreamChunkInterceptRequest) (pluginapi.StreamChunkInterceptResponse, error) {
	if f.interceptStreamChunk == nil {
		return pluginapi.StreamChunkInterceptResponse{}, fmt.Errorf("missing stream chunk interceptor callback")
	}
	return f.interceptStreamChunk(ctx, req)
}

func makePluginDir(t *testing.T, ids ...string) string {
	t.Helper()
	root := t.TempDir()
	archDir := filepath.Join(root, runtime.GOOS, runtime.GOARCH)
	if errMkdirAll := os.MkdirAll(archDir, 0o755); errMkdirAll != nil {
		t.Fatalf("MkdirAll() error = %v", errMkdirAll)
	}
	for _, id := range ids {
		path := filepath.Join(archDir, id+pluginExtension(runtime.GOOS))
		if errWriteFile := os.WriteFile(path, []byte("x"), 0o644); errWriteFile != nil {
			t.Fatalf("WriteFile(%s) error = %v", path, errWriteFile)
		}
	}
	return root
}

func makeVersionedPluginDir(t *testing.T, id string, versions ...string) (string, map[string]string) {
	t.Helper()
	root := t.TempDir()
	paths := make(map[string]string, len(versions))
	for _, version := range versions {
		paths[version] = writeVersionedPluginFile(t, root, id, version)
	}
	return root, paths
}

func writeVersionedPluginFile(t *testing.T, root, id, version string) string {
	t.Helper()
	archDir := filepath.Join(root, runtime.GOOS, runtime.GOARCH)
	if errMkdirAll := os.MkdirAll(archDir, 0o755); errMkdirAll != nil {
		t.Fatalf("MkdirAll() error = %v", errMkdirAll)
	}
	path := filepath.Join(archDir, fmt.Sprintf("%s-v%s%s", id, version, pluginExtension(runtime.GOOS)))
	if errWriteFile := os.WriteFile(path, []byte("x"), 0o644); errWriteFile != nil {
		t.Fatalf("WriteFile(%s) error = %v", path, errWriteFile)
	}
	return path
}

func enabledPluginConfigWithStoreVersion(t *testing.T, version string) config.PluginInstanceConfig {
	t.Helper()
	var node yaml.Node
	if errDecode := yaml.Unmarshal([]byte(fmt.Sprintf("store:\n  version: %s\n", version)), &node); errDecode != nil {
		t.Fatalf("yaml.Unmarshal() error = %v", errDecode)
	}
	enabled := true
	return config.PluginInstanceConfig{
		Enabled: &enabled,
		Raw:     *node.Content[0],
	}
}
