package pluginhost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

const (
	dataPlaneBasePath = "/v1"
	// DataPlaneMaxBodyBytes caps the body of a plugin data-plane request. The API
	// layer installs the same cap before authentication so that a frontend-auth
	// provider cannot be made to buffer more than a data-plane handler would accept.
	DataPlaneMaxBodyBytes int64 = 32 << 20
	// dataPlaneManagementRoot is the host management namespace. Plugin
	// data-plane routes may never be registered under it.
	dataPlaneManagementRoot = "/v0"
	// dataPlaneManagementRootV8 is the active management namespace served by
	// registerManagementV8Routes; plugin routes must never live inside it.
	dataPlaneManagementRootV8 = "/v8/management"
	// dataPlaneManagementPage is the native management page path.
	dataPlaneManagementPage = "/management.html"
)

// RoutePattern describes one native host route that plugin data-plane routes must not shadow.
type RoutePattern struct {
	Method string
	Path   string
}

type dataPlaneRouteRecord struct {
	pluginID string
	path     string
	version  string
	// upstreamPath is the resolved backend target path for the route: the
	// plugin-declared UpstreamPath, or Path with a leading "/v1" stripped when
	// none was declared. Empty means the route has no upstream path.
	upstreamPath string
	// runtimeGeneration is the plugin runtime that registered the route.
	runtimeGeneration uint64
	route             pluginapi.DataPlaneRoute
}

// dataPlaneUpstreamPathContextKey carries the resolved upstream path of the
// plugin data-plane route serving the current request.
type dataPlaneUpstreamPathContextKey struct{}

// withDataPlaneUpstreamPath returns ctx annotated with the upstream path of the
// matched data-plane route. An empty path leaves ctx unchanged.
func withDataPlaneUpstreamPath(ctx context.Context, upstreamPath string) context.Context {
	if ctx == nil || upstreamPath == "" {
		return ctx
	}
	return context.WithValue(ctx, dataPlaneUpstreamPathContextKey{}, upstreamPath)
}

// hostExecutionInProgressKey marks a context that is already running a host
// model execution. A plugin called from inside that execution must not inherit
// the declared target of the data-plane request that started it.
type hostExecutionInProgressKey struct{}

func withHostExecutionInProgress(ctx context.Context) context.Context {
	return context.WithValue(ctx, hostExecutionInProgressKey{}, true)
}

func hostExecutionInProgress(ctx context.Context) bool {
	inProgress, _ := ctx.Value(hostExecutionInProgressKey{}).(bool)
	return inProgress
}

// withoutDataPlaneUpstreamPath drops the declared target from a context.
func withoutDataPlaneUpstreamPath(ctx context.Context) context.Context {
	if dataPlaneUpstreamPathFromContext(ctx) == "" {
		return ctx
	}
	return context.WithValue(ctx, dataPlaneUpstreamPathContextKey{}, "")
}

// dataPlaneUpstreamPathFromContext returns the upstream path of the plugin
// data-plane route serving ctx, or "" for any other request.
func dataPlaneUpstreamPathFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	upstreamPath, _ := ctx.Value(dataPlaneUpstreamPathContextKey{}).(string)
	return upstreamPath
}

// RegisterDataPlaneRoutes rebuilds the plugin-owned public data-plane route table.
func (h *Host) RegisterDataPlaneRoutes(ctx context.Context, reserved []RoutePattern) {
	if h == nil {
		return
	}

	h.mu.Lock()
	// Ordered against other data-plane rebuilds, and abandoned when the plugin set changes
	// meanwhile: advancePluginLifecycleLocked advances this sequence as well. A management
	// route refresh alone does not, because it does not change the plugin set.
	h.dataPlaneRebuildSeq++
	seq := h.dataPlaneRebuildSeq
	h.mu.Unlock()

	nextRoutes := make(map[string]dataPlaneRouteRecord)
	for _, record := range h.activeRecords() {
		plugin := record.plugin.Capabilities.DataPlaneAPI
		if plugin == nil || h.isPluginFused(record.id) {
			continue
		}
		// Captured before the registrar runs: a reload during the call must not tag the
		// routes it returns with the replacement's generation.
		runtimeGeneration, _ := h.pluginRuntimeIdentity(record)
		resp, errRegister := h.callDataPlaneRegistrar(ctx, record, plugin)
		if errRegister != nil {
			log.Warnf("pluginhost: data-plane registrar %s failed: %v", record.id, errRegister)
			continue
		}

		for _, item := range resp.Routes {
			method, path, upstreamPath, okRoute := normalizeDataPlaneRoute(item)
			if !okRoute {
				log.Warnf("pluginhost: plugin %s declared invalid data-plane route %s %s", record.id, item.Method, item.Path)
				continue
			}
			key := dataPlaneRouteKey(method, path)
			if routePatternReserved(reserved, method, path) {
				log.Warnf("pluginhost: plugin %s data-plane route %s conflicts with an existing route and was skipped", record.id, key)
				continue
			}
			if _, exists := nextRoutes[key]; exists {
				log.Warnf("pluginhost: plugin %s data-plane route %s conflicts with a higher-priority plugin and was skipped", record.id, key)
				continue
			}
			item.Method = method
			item.Path = path
			item.UpstreamPath = upstreamPath
			nextRoutes[key] = dataPlaneRouteRecord{
				pluginID:          record.id,
				path:              record.path,
				version:           record.version,
				upstreamPath:      upstreamPath,
				runtimeGeneration: runtimeGeneration,
				route:             item,
			}
		}
	}

	h.mu.Lock()
	if h.dataPlaneRebuildSeq != seq {
		// A newer rebuild, or a plugin change, makes this table outdated; whatever is
		// current installs its own instead of this one being published over it.
		h.mu.Unlock()
		return
	}
	for key, routeRecord := range nextRoutes {
		if routeRecord.runtimeGeneration != 0 {
			loaded := h.loaded[routeRecord.pluginID]
			if loaded == nil || loaded.runtimeGeneration != routeRecord.runtimeGeneration {
				delete(nextRoutes, key)
			}
		}
	}
	h.dataPlaneRoutes = nextRoutes
	h.mu.Unlock()
}

func (h *Host) callDataPlaneRegistrar(ctx context.Context, record capabilityRecord, plugin pluginapi.DataPlaneAPI) (resp pluginapi.DataPlaneRegistrationResponse, err error) {
	if h == nil || plugin == nil || h.isPluginFused(record.id) || !h.recordCurrent(record) {
		return pluginapi.DataPlaneRegistrationResponse{}, nil
	}
	runtimeGeneration, _ := h.pluginRuntimeIdentity(record)
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePluginForGeneration(record.id, runtimeGeneration, "DataPlaneAPI.RegisterDataPlane", recovered)
			resp = pluginapi.DataPlaneRegistrationResponse{}
			err = fmt.Errorf("data-plane registrar panic: %v", recovered)
		}
	}()
	return plugin.RegisterDataPlane(ctx, pluginapi.DataPlaneRegistrationRequest{
		Plugin:   record.meta,
		BasePath: dataPlaneBasePath,
	})
}

// normalizeDataPlaneRoute validates a plugin-declared route and returns its
// normalized method, public path and resolved upstream path. Any absolute
// public path is accepted except paths in the host management namespace
// ("/v0"); native-route conflicts are checked separately by the caller.
func normalizeDataPlaneRoute(item pluginapi.DataPlaneRoute) (string, string, string, bool) {
	if item.Handler == nil {
		return "", "", "", false
	}
	method := strings.ToUpper(strings.TrimSpace(item.Method))
	if method == "" {
		method = http.MethodGet
	}
	if strings.ContainsAny(method, " \t\r\n") {
		return "", "", "", false
	}

	path := strings.TrimSpace(item.Path)
	if !validDataPlanePublicPath(path) {
		return "", "", "", false
	}

	upstreamPath := strings.TrimSpace(item.UpstreamPath)
	if upstreamPath != "" {
		if !validDataPlaneUpstreamPath(upstreamPath) {
			return "", "", "", false
		}
	} else {
		upstreamPath = deriveDataPlaneUpstreamPath(path)
	}
	return method, path, upstreamPath, true
}

// validDataPlanePublicPath reports whether path is a clean, exact, absolute
// public path outside the management namespace.
func validDataPlanePublicPath(path string) bool {
	if path == "" || !strings.HasPrefix(path, "/") {
		return false
	}
	if strings.HasSuffix(path, "/") || strings.Contains(path, "//") {
		return false
	}
	// "%" is rejected because the router matches the decoded request path while
	// the route table stores the declared literal, so a percent-encoded segment
	// would register a route that ordinary requests can never reach.
	if strings.ContainsAny(path, " \t\r\n?#\\%") {
		return false
	}
	for i := 0; i < len(path); i++ {
		if path[i] < 0x20 || path[i] == 0x7f {
			return false
		}
	}
	if strings.Contains(path, ":") || strings.Contains(path, "*") || strings.Contains(path, "..") {
		return false
	}
	// The management page is served natively (GET only); reserving it stops a
	// plugin from claiming another method and reaching the safe-mode and Home
	// heartbeat exemptions.
	if path == dataPlaneManagementPage {
		return false
	}
	for _, root := range []string{dataPlaneManagementRoot, dataPlaneManagementRootV8} {
		if path == root || strings.HasPrefix(path, root+"/") {
			return false
		}
	}
	return true
}

// validDataPlaneUpstreamPath reports whether upstreamPath is a clean absolute
// path that cannot change the provider host, scheme or path root when appended
// to a provider base URL.
func validDataPlaneUpstreamPath(upstreamPath string) bool {
	if !strings.HasPrefix(upstreamPath, "/") || strings.HasSuffix(upstreamPath, "/") {
		return false
	}
	if strings.Contains(upstreamPath, "..") || strings.Contains(upstreamPath, "//") {
		return false
	}
	if strings.ContainsAny(upstreamPath, "%@\\?# ") {
		return false
	}
	for i := 0; i < len(upstreamPath); i++ {
		if upstreamPath[i] < 0x20 || upstreamPath[i] == 0x7f {
			return false
		}
	}
	return true
}

// deriveDataPlaneUpstreamPath derives the upstream path for a route that did
// not declare one by stripping a leading "/v1" segment from the public path.
// It returns "" when the result is not a valid upstream path.
func deriveDataPlaneUpstreamPath(path string) string {
	derived := path
	if path == dataPlaneBasePath || strings.HasPrefix(path, dataPlaneBasePath+"/") {
		derived = strings.TrimPrefix(path, dataPlaneBasePath)
	}
	if derived == "" || !validDataPlaneUpstreamPath(derived) {
		return ""
	}
	return derived
}

func routePatternReserved(reserved []RoutePattern, method, path string) bool {
	for _, pattern := range reserved {
		patternMethod := strings.ToUpper(strings.TrimSpace(pattern.Method))
		if patternMethod != "" && patternMethod != method {
			continue
		}
		if routePatternMatches(pattern.Path, path) {
			return true
		}
	}
	return false
}

// routePatternMatches reports whether a native route pattern covers an exact path.
// A ":name" segment matches exactly one path segment and a trailing "*name"
// segment matches the rest of the path.
func routePatternMatches(pattern, path string) bool {
	pattern = strings.TrimSpace(pattern)
	path = strings.TrimSpace(path)
	if pattern == "" || path == "" {
		return false
	}
	if !strings.HasPrefix(pattern, "/") {
		pattern = "/" + pattern
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}

	patternSegments := strings.Split(strings.TrimPrefix(pattern, "/"), "/")
	pathSegments := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for index, segment := range patternSegments {
		if strings.HasPrefix(segment, "*") {
			return index < len(pathSegments)
		}
		if index >= len(pathSegments) {
			return false
		}
		if strings.HasPrefix(segment, ":") {
			if pathSegments[index] == "" {
				return false
			}
			continue
		}
		if segment != pathSegments[index] {
			return false
		}
	}
	return len(patternSegments) == len(pathSegments)
}

// HasDataPlaneRoute reports whether an active plugin owns the exact method and path.
func (h *Host) HasDataPlaneRoute(method, path string) bool {
	if h == nil {
		return false
	}
	key := dataPlaneRouteKey(method, path)
	h.mu.Lock()
	record, okRoute := h.dataPlaneRoutes[key]
	h.mu.Unlock()
	if !okRoute || record.route.Handler == nil {
		return false
	}
	if h.isPluginFused(record.pluginID) {
		return false
	}
	// A route that ServeDataPlaneHTTP would refuse must not be advertised: callers would
	// authenticate (and a frontend-auth provider would read the body) just to get a 404.
	return h.pluginIdentityCurrent(record.pluginID, record.path, record.version) && h.dataPlaneRuntimeCurrent(record)
}

func dataPlaneRouteKey(method, path string) string {
	// The path is not trimmed: a request for "/custom " decodes to a path with a
	// trailing space, and trimming it here would match a declared "/custom".
	return strings.ToUpper(strings.TrimSpace(method)) + " " + path
}

// dataPlaneHopByHopHeaders lists connection-specific headers that must never be
// forwarded from a plugin response.
// dataPlaneHopByHopHeaders lists the headers a plugin response never forwards: the RFC 7230
// hop-by-hop headers and security-sensitive ones. Set-Cookie is excluded because it would be
// planted on the gateway's origin.
var dataPlaneHopByHopHeaders = map[string]struct{}{
	"Connection":          {},
	"Keep-Alive":          {},
	"Proxy-Authenticate":  {},
	"Proxy-Authorization": {},
	"Te":                  {},
	"Trailer":             {},
	"Transfer-Encoding":   {},
	"Upgrade":             {},
	"Set-Cookie":          {},
}

// ServeDataPlaneHTTP dispatches a public plugin data-plane request to the
// route's owning plugin and writes its raw response.
func (h *Host) ServeDataPlaneHTTP(w http.ResponseWriter, r *http.Request) bool {
	if h == nil || w == nil || r == nil || r.URL == nil {
		return false
	}
	// Match the route again under the host lock and verify plugin identity
	// before reading the request body or invoking plugin code.
	record, okRoute := h.dataPlaneRouteForRequest(r.Method, r.URL.Path)
	if !okRoute {
		return false
	}

	var body []byte
	if r.Body != nil {
		limited := http.MaxBytesReader(w, r.Body, DataPlaneMaxBodyBytes)
		var errRead error
		body, errRead = io.ReadAll(limited)
		if errRead != nil {
			_ = limited.Close()
			statusCode := http.StatusBadRequest
			var maxBytesErr *http.MaxBytesError
			if errors.As(errRead, &maxBytesErr) {
				statusCode = http.StatusRequestEntityTooLarge
			}
			http.Error(w, "failed to read plugin data-plane request body", statusCode)
			return true
		}
		if errClose := limited.Close(); errClose != nil {
			log.Warnf("pluginhost: failed to close plugin data-plane request body: %v", errClose)
		}
	}
	r.Body = io.NopCloser(bytes.NewReader(body))

	// Expose the route's resolved upstream path to host callbacks issued while
	// the plugin serves this request (for example host.model.execute).
	handlerCtx := withDataPlaneUpstreamPath(r.Context(), record.upstreamPath)
	resp, errHandle := h.callDataPlaneHandler(handlerCtx, record, pluginapi.DataPlaneRequest{
		Method:  r.Method,
		Path:    r.URL.Path,
		Headers: cloneHeader(r.Header),
		Query:   cloneValues(r.URL.Query()),
		Body:    bytes.Clone(body),
	})
	if errHandle != nil {
		log.Warnf("pluginhost: data-plane handler %s failed: %v", record.pluginID, errHandle)
		http.Error(w, "plugin data-plane handler failed", http.StatusBadGateway)
		return true
	}

	statusCode := resp.StatusCode
	if statusCode == 0 {
		statusCode = http.StatusOK
	}
	// Validate before writing anything: a 1xx or an out-of-range code makes
	// net/http misbehave on the response writer, and the plugin's headers must
	// not leak alongside the gateway error.
	if statusCode < 200 || statusCode > 599 {
		log.Warnf("pluginhost: plugin %s returned invalid data-plane status %d", record.pluginID, resp.StatusCode)
		http.Error(w, "plugin returned an invalid status code", http.StatusBadGateway)
		return true
	}
	writeDataPlaneResponseHeaders(w.Header(), resp.Headers)
	// A body is not allowed on 204/304 and must not be sent for HEAD.
	if r.Method == http.MethodHead || statusCode == http.StatusNoContent || statusCode == http.StatusResetContent || statusCode == http.StatusNotModified {
		w.WriteHeader(statusCode)
		return true
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(resp.Body)))
	w.WriteHeader(statusCode)
	if _, errWrite := w.Write(resp.Body); errWrite != nil {
		log.Warnf("pluginhost: failed to write plugin data-plane response: %v", errWrite)
	}
	return true
}

func (h *Host) dataPlaneRouteForRequest(method, path string) (dataPlaneRouteRecord, bool) {
	key := dataPlaneRouteKey(method, path)
	h.mu.Lock()
	record, okRoute := h.dataPlaneRoutes[key]
	h.mu.Unlock()
	if !okRoute || record.route.Handler == nil || h.isPluginFused(record.pluginID) {
		return dataPlaneRouteRecord{}, false
	}
	if !h.pluginIdentityCurrent(record.pluginID, record.path, record.version) || !h.dataPlaneRuntimeCurrent(record) {
		return dataPlaneRouteRecord{}, false
	}
	return record, true
}

// dataPlaneRuntimeCurrent reports whether the runtime generation that registered the route is
// still the loaded one. A route without a generation (in-memory plugins) is always current.
func (h *Host) dataPlaneRuntimeCurrent(record dataPlaneRouteRecord) bool {
	if h == nil || record.runtimeGeneration == 0 {
		return true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	loaded := h.loaded[record.pluginID]
	return loaded != nil && loaded.runtimeGeneration == record.runtimeGeneration
}

func (h *Host) callDataPlaneHandler(ctx context.Context, record dataPlaneRouteRecord, req pluginapi.DataPlaneRequest) (resp pluginapi.DataPlaneResponse, err error) {
	if h == nil || record.route.Handler == nil {
		return pluginapi.DataPlaneResponse{}, fmt.Errorf("data-plane route is unavailable")
	}
	if h.isPluginFused(record.pluginID) || !h.pluginIdentityCurrent(record.pluginID, record.path, record.version) ||
		!h.dataPlaneRuntimeCurrent(record) {
		return pluginapi.DataPlaneResponse{}, fmt.Errorf("data-plane route plugin %s is no longer active", record.pluginID)
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePluginForGeneration(record.pluginID, record.runtimeGeneration, "DataPlaneHandler.HandleDataPlane", recovered)
			resp = pluginapi.DataPlaneResponse{}
			err = fmt.Errorf("data-plane handler panic: %v", recovered)
		}
	}()
	return record.route.Handler.HandleDataPlane(ctx, req)
}

// writeDataPlaneResponseHeaders copies only end-to-end response headers. The
// upstream Content-Length is never forwarded: the final body length is set by
// ServeDataPlaneHTTP after filtering.
func writeDataPlaneResponseHeaders(dst, src http.Header) {
	if dst == nil || len(src) == 0 {
		return
	}
	connectionHeaders := make(map[string]struct{})
	for key, values := range src {
		if http.CanonicalHeaderKey(key) != "Connection" {
			continue
		}
		for _, value := range values {
			for _, token := range strings.Split(value, ",") {
				token = http.CanonicalHeaderKey(strings.TrimSpace(token))
				if token != "" {
					connectionHeaders[token] = struct{}{}
				}
			}
		}
	}
	for key, values := range src {
		canonical := http.CanonicalHeaderKey(key)
		if canonical == "Content-Length" {
			continue
		}
		if _, hopByHop := dataPlaneHopByHopHeaders[canonical]; hopByHop {
			continue
		}
		if _, connectionSpecific := connectionHeaders[canonical]; connectionSpecific {
			continue
		}
		// The host owns its CORS headers and trace id: they are already on the response, and a
		// second value (two origins, for example) makes browsers reject it.
		if handlers.IsCPAReservedResponseHeader(canonical) {
			continue
		}
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}
