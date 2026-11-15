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

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

const (
	dataPlaneBasePath           = "/v1"
	maxDataPlaneBodyBytes int64 = 32 << 20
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
	route    pluginapi.DataPlaneRoute
}

// RegisterDataPlaneRoutes rebuilds the plugin-owned public data-plane route table.
func (h *Host) RegisterDataPlaneRoutes(ctx context.Context, reserved []RoutePattern) {
	if h == nil {
		return
	}

	nextRoutes := make(map[string]dataPlaneRouteRecord)
	for _, record := range h.activeRecords() {
		plugin := record.plugin.Capabilities.DataPlaneAPI
		if plugin == nil || h.isPluginFused(record.id) {
			continue
		}
		resp, errRegister := h.callDataPlaneRegistrar(ctx, record, plugin)
		if errRegister != nil {
			log.Warnf("pluginhost: data-plane registrar %s failed: %v", record.id, errRegister)
			continue
		}

		for _, item := range resp.Routes {
			method, path, okRoute := normalizeDataPlaneRoute(item)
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
			nextRoutes[key] = dataPlaneRouteRecord{
				pluginID: record.id,
				path:     record.path,
				version:  record.version,
				route:    item,
			}
		}
	}

	h.mu.Lock()
	h.dataPlaneRoutes = nextRoutes
	h.mu.Unlock()
}

func (h *Host) callDataPlaneRegistrar(ctx context.Context, record capabilityRecord, plugin pluginapi.DataPlaneAPI) (resp pluginapi.DataPlaneRegistrationResponse, err error) {
	if h == nil || plugin == nil || h.isPluginFused(record.id) || !h.recordCurrent(record) {
		return pluginapi.DataPlaneRegistrationResponse{}, nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(record.id, "DataPlaneAPI.RegisterDataPlane", recovered)
			resp = pluginapi.DataPlaneRegistrationResponse{}
			err = fmt.Errorf("data-plane registrar panic: %v", recovered)
		}
	}()
	return plugin.RegisterDataPlane(ctx, pluginapi.DataPlaneRegistrationRequest{
		Plugin:   record.meta,
		BasePath: dataPlaneBasePath,
	})
}

func normalizeDataPlaneRoute(item pluginapi.DataPlaneRoute) (string, string, bool) {
	if item.Handler == nil {
		return "", "", false
	}
	method := strings.ToUpper(strings.TrimSpace(item.Method))
	if method == "" {
		method = http.MethodGet
	}
	if strings.ContainsAny(method, " \t\r\n") {
		return "", "", false
	}

	path := strings.TrimSpace(item.Path)
	if path == "" || !strings.HasPrefix(path, dataPlaneBasePath+"/") {
		return "", "", false
	}
	if strings.HasSuffix(path, "/") || strings.Contains(path, "//") {
		return "", "", false
	}
	if strings.ContainsAny(path, " \t\r\n?#\\") {
		return "", "", false
	}
	if strings.Contains(path, ":") || strings.Contains(path, "*") || strings.Contains(path, "..") {
		return "", "", false
	}
	return method, path, true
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
	return h.pluginIdentityCurrent(record.pluginID, record.path, record.version)
}

func dataPlaneRouteKey(method, path string) string {
	return strings.ToUpper(strings.TrimSpace(method)) + " " + strings.TrimSpace(path)
}

// dataPlaneHopByHopHeaders lists connection-specific headers that must never be
// forwarded from a plugin response.
var dataPlaneHopByHopHeaders = map[string]struct{}{
	"Connection":          {},
	"Keep-Alive":          {},
	"Proxy-Authenticate":  {},
	"Proxy-Authorization": {},
	"Te":                  {},
	"Trailer":             {},
	"Transfer-Encoding":   {},
	"Upgrade":             {},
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
		limited := http.MaxBytesReader(w, r.Body, maxDataPlaneBodyBytes)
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

	resp, errHandle := h.callDataPlaneHandler(r.Context(), record, pluginapi.DataPlaneRequest{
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

	writeDataPlaneResponseHeaders(w.Header(), resp.Headers)
	statusCode := resp.StatusCode
	if statusCode == 0 {
		statusCode = http.StatusOK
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
	if !h.pluginIdentityCurrent(record.pluginID, record.path, record.version) {
		return dataPlaneRouteRecord{}, false
	}
	return record, true
}

func (h *Host) callDataPlaneHandler(ctx context.Context, record dataPlaneRouteRecord, req pluginapi.DataPlaneRequest) (resp pluginapi.DataPlaneResponse, err error) {
	if h == nil || record.route.Handler == nil {
		return pluginapi.DataPlaneResponse{}, fmt.Errorf("data-plane route is unavailable")
	}
	if h.isPluginFused(record.pluginID) || !h.pluginIdentityCurrent(record.pluginID, record.path, record.version) {
		return pluginapi.DataPlaneResponse{}, fmt.Errorf("data-plane route plugin %s is no longer active", record.pluginID)
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(record.pluginID, "DataPlaneHandler.HandleDataPlane", recovered)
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
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}
