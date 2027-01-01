package pluginhost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/htmlsanitize"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

const (
	managementBasePath      = "/v0/management"
	resourcePluginBasePath  = "/v0/resource/plugins"
	legacyPluginRoutePrefix = "/plugins"
)

const (
	ScopedManagementHeaderGeneration = "X-CPA-Plugin-Generation"
	ScopedManagementHeaderSHA256     = "X-CPA-Plugin-SHA256"

	ScopedManagementErrInvalidPluginID    = "invalid_plugin_id"
	ScopedManagementErrInvalidPath        = "invalid_plugin_route_path"
	ScopedManagementErrInvalidGeneration  = "invalid_plugin_generation"
	ScopedManagementErrRouteNotFound      = "plugin_route_not_found"
	ScopedManagementErrRouteOwnerMismatch = "plugin_route_owner_mismatch"
	ScopedManagementErrPluginFused        = "plugin_fused"
	ScopedManagementErrGenerationMismatch = "plugin_generation_mismatch"
	ScopedManagementErrArtifactMismatch   = "plugin_artifact_mismatch"
)

// ScopedManagementRequest defines the atomic identity assertions for plugin-scoped route invocation.
type ScopedManagementRequest struct {
	PluginID           string
	Subpath            string
	RawSubpath         string
	ExpectedGeneration uint64
	ExpectedSHA256     string
}

// ScopedManagementError describes a deterministic rejection returned before invoking a plugin handler.
type ScopedManagementError struct {
	StatusCode int
	Code       string
	Message    string
}

type managementRouteRecord struct {
	pluginID          string
	path              string
	version           string
	schemaVersion     uint32
	runtimeGeneration uint64
	artifactSHA256    string
	route             pluginapi.ManagementRoute
}

type resourceRouteRecord struct {
	pluginID string
	path     string
	version  string
	route    pluginapi.ResourceRoute
}

// UpdateReservedManagementRoutes stores the active core reserved Management API routes
// and immediately prunes any conflicting plugin routes before an out-of-lock rebuild finishes.
func (h *Host) UpdateReservedManagementRoutes(reserved map[string]struct{}) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.setReservedManagementRoutesLocked(reserved)
	h.managementRebuildSeq++
	h.pruneReservedManagementRoutesLocked()
}

func (h *Host) setReservedManagementRoutesLocked(reserved map[string]struct{}) {
	if len(reserved) == 0 {
		return
	}
	copied := make(map[string]struct{}, len(reserved))
	for key := range reserved {
		copied[key] = struct{}{}
	}
	h.reservedManagementRoutes = copied
}

func (h *Host) pruneReservedManagementRoutesLocked() {
	if len(h.reservedManagementRoutes) == 0 {
		return
	}
	for key, routeRecord := range h.managementRoutes {
		if IsReservedManagementRoute(h.reservedManagementRoutes, routeRecord.route.Method, routeRecord.route.Path) {
			delete(h.managementRoutes, key)
		}
	}
}

// RegisterManagementRoutes rebuilds the plugin-owned Management API and resource route tables.
func (h *Host) RegisterManagementRoutes(ctx context.Context, reserved map[string]struct{}) {
	if h == nil {
		return
	}

	h.mu.Lock()
	h.setReservedManagementRoutesLocked(reserved)
	h.pruneReservedManagementRoutesLocked()
	effectiveReserved := make(map[string]struct{}, len(h.reservedManagementRoutes))
	for key := range h.reservedManagementRoutes {
		effectiveReserved[key] = struct{}{}
	}
	h.managementRebuildSeq++
	seq := h.managementRebuildSeq
	records := h.activeRecordsFromSnapshotLocked(h.Snapshot())
	h.mu.Unlock()

	nextRoutes := make(map[string]managementRouteRecord)
	nextResources := make(map[string]resourceRouteRecord)
	for _, record := range records {
		plugin := record.plugin.Capabilities.ManagementAPI
		if plugin == nil || h.isPluginFused(record.id) {
			continue
		}
		runtimeGeneration, artifactSHA256 := h.pluginRuntimeIdentity(record)
		resp, errRegister := h.callManagementRegistrar(ctx, record, runtimeGeneration, plugin)
		if errRegister != nil {
			log.Warnf("pluginhost: management registrar %s failed: %v", record.id, errRegister)
			continue
		}
		for _, item := range resp.Routes {
			method, path, okRoute := normalizeManagementRoute(item)
			if !okRoute {
				log.Warnf("pluginhost: plugin %s declared invalid management route %s %s", record.id, item.Method, item.Path)
				continue
			}
			if routeDeclaresLegacyMenuResource(method, item) {
				if !registerResourceRoute(nextResources, record, resourceRouteFromManagementRoute(item)) {
					log.Warnf("pluginhost: plugin %s declared invalid resource route %s", record.id, item.Path)
				}
				continue
			}
			key := managementRouteKey(method, path)
			if IsReservedManagementRoute(effectiveReserved, method, path) {
				log.Warnf("pluginhost: plugin %s management route %s conflicts with an existing route and was skipped", record.id, key)
				continue
			}
			if _, exists := nextRoutes[key]; exists {
				log.Warnf("pluginhost: plugin %s management route %s conflicts with a higher-priority plugin and was skipped", record.id, key)
				continue
			}
			item.Method = method
			item.Path = path
			nextRoutes[key] = managementRouteRecord{
				pluginID:          record.id,
				path:              record.path,
				version:           record.version,
				schemaVersion:     record.plugin.SchemaVersion,
				runtimeGeneration: runtimeGeneration,
				artifactSHA256:    artifactSHA256,
				route:             item,
			}
		}

		for _, item := range resp.Resources {
			if !registerResourceRoute(nextResources, record, item) {
				log.Warnf("pluginhost: plugin %s declared invalid resource route %s", record.id, item.Path)
			}
		}
	}

	h.mu.Lock()
	if h.managementRebuildSeq != seq {
		h.mu.Unlock()
		return
	}
	for key, routeRecord := range nextRoutes {
		if IsReservedManagementRoute(h.reservedManagementRoutes, routeRecord.route.Method, routeRecord.route.Path) {
			delete(nextRoutes, key)
			continue
		}
		if routeRecord.runtimeGeneration != 0 {
			lp := h.loaded[routeRecord.pluginID]
			if lp == nil || lp.runtimeGeneration != routeRecord.runtimeGeneration {
				delete(nextRoutes, key)
			}
		}
	}
	h.managementRoutes = nextRoutes
	h.resourceRoutes = nextResources
	h.mu.Unlock()
}

func (h *Host) callManagementRegistrar(ctx context.Context, record capabilityRecord, runtimeGeneration uint64, plugin pluginapi.ManagementAPI) (resp pluginapi.ManagementRegistrationResponse, err error) {
	if h == nil || plugin == nil || h.isPluginFused(record.id) || !h.recordCurrent(record) {
		return pluginapi.ManagementRegistrationResponse{}, nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePluginForGeneration(record.id, runtimeGeneration, "ManagementAPI.RegisterManagement", recovered)
			resp = pluginapi.ManagementRegistrationResponse{}
			err = fmt.Errorf("management registrar panic: %v", recovered)
		}
	}()
	return plugin.RegisterManagement(ctx, pluginapi.ManagementRegistrationRequest{
		Plugin:           record.meta,
		BasePath:         managementBasePath,
		ResourceBasePath: resourcePluginBasePath + "/" + record.id,
	})
}

func normalizeManagementRoute(item pluginapi.ManagementRoute) (string, string, bool) {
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

	path := strings.Trim(item.Path, " \t\r\n")
	if path == "" {
		return "", "", false
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if strings.HasPrefix(path, managementBasePath+"/") {
		path = strings.TrimPrefix(path, managementBasePath)
	}
	path = strings.TrimRight(path, "/")
	if !isCanonicalManagementSubpath(path) {
		return "", "", false
	}
	fullPath := managementBasePath + path
	if !strings.HasPrefix(fullPath, managementBasePath+"/") {
		return "", "", false
	}
	return method, fullPath, true
}

func isCanonicalManagementSubpath(subpath string) bool {
	if len(subpath) <= 1 || !strings.HasPrefix(subpath, "/") || strings.HasSuffix(subpath, "/") || !utf8.ValidString(subpath) {
		return false
	}
	if strings.Contains(subpath, "..") || strings.Contains(subpath, "//") {
		return false
	}
	for _, r := range subpath {
		if r <= 0x20 || r == 0x7f || unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
		switch r {
		case ':', '*', '%', '\\', ';', '?', '#':
			return false
		}
	}
	for _, segment := range strings.Split(subpath[1:], "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

func isScopedManagementMethodAllowed(method string) bool {
	switch strings.ToUpper(strings.TrimSpace(method)) {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead:
		return true
	default:
		return false
	}
}

func isPluginAuthURLManagementPath(fullPath string) bool {
	const prefix, suffix = "/v0/management/", "-auth-url"
	trimmed := strings.TrimSpace(fullPath)
	if !strings.HasPrefix(trimmed, prefix) || !strings.HasSuffix(trimmed, suffix) {
		return false
	}
	provider := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(trimmed, prefix), suffix)))
	if provider == "" {
		return false
	}
	for _, r := range provider {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9':
		case r == '-':
		default:
			return false
		}
	}
	return true
}

// IsReservedManagementRoute matches exact and parameterized method/path pairs.
func IsReservedManagementRoute(reserved map[string]struct{}, method, fullPath string) bool {
	if len(reserved) == 0 {
		return false
	}
	method = strings.ToUpper(strings.TrimSpace(method))
	fullPath = strings.TrimSpace(fullPath)
	if _, exists := reserved[managementRouteKey(method, fullPath)]; exists {
		return true
	}
	for pattern := range reserved {
		if !strings.Contains(pattern, ":") && !strings.Contains(pattern, "*") {
			continue
		}
		reservedMethod, reservedPath, okSplit := strings.Cut(pattern, " ")
		if !okSplit || !strings.EqualFold(strings.TrimSpace(reservedMethod), method) {
			continue
		}
		if matchReservedManagementPattern(strings.TrimSpace(reservedPath), fullPath) {
			return true
		}
	}
	return false
}

func matchReservedManagementPattern(patternPath, candidatePath string) bool {
	patTrimmed := strings.Trim(patternPath, "/")
	candTrimmed := strings.Trim(candidatePath, "/")
	if patTrimmed == "" || candTrimmed == "" {
		return patTrimmed == candTrimmed
	}
	patSegments := strings.Split(patTrimmed, "/")
	candSegments := strings.Split(candTrimmed, "/")
	for i, patSegment := range patSegments {
		if strings.HasPrefix(patSegment, "*") {
			return i < len(candSegments)
		}
		if i >= len(candSegments) {
			return false
		}
		if strings.HasPrefix(patSegment, ":") {
			if candSegments[i] == "" {
				return false
			}
			continue
		}
		if patSegment != candSegments[i] {
			return false
		}
	}
	return len(patSegments) == len(candSegments)
}

func (h *Host) pluginRuntimeIdentity(record capabilityRecord) (uint64, string) {
	if record.loaded != nil {
		return record.loaded.runtimeGeneration, record.loaded.artifactSHA256
	}
	if h == nil {
		return 0, ""
	}
	h.mu.Lock()
	lp := h.loaded[record.id]
	h.mu.Unlock()
	if lp == nil {
		return 0, ""
	}
	return lp.runtimeGeneration, lp.artifactSHA256
}

func routeDeclaresLegacyMenuResource(method string, item pluginapi.ManagementRoute) bool {
	return strings.EqualFold(strings.TrimSpace(method), http.MethodGet) && strings.TrimSpace(item.Menu) != ""
}

func resourceRouteFromManagementRoute(item pluginapi.ManagementRoute) pluginapi.ResourceRoute {
	return pluginapi.ResourceRoute{
		Path:        item.Path,
		Menu:        item.Menu,
		Description: item.Description,
		Handler:     item.Handler,
	}
}

func registerResourceRoute(routes map[string]resourceRouteRecord, record capabilityRecord, item pluginapi.ResourceRoute) bool {
	path, okRoute := normalizeResourceRoute(record.id, item)
	if !okRoute {
		return false
	}
	key := managementRouteKey(http.MethodGet, path)
	if _, exists := routes[key]; exists {
		log.Warnf("pluginhost: plugin %s resource route %s conflicts with a higher-priority plugin and was skipped", record.id, key)
		return true
	}
	item.Path = path
	routes[key] = resourceRouteRecord{
		pluginID: record.id,
		path:     record.path,
		version:  record.version,
		route:    item,
	}
	return true
}

func normalizeResourceRoute(pluginID string, item pluginapi.ResourceRoute) (string, bool) {
	if item.Handler == nil {
		return "", false
	}
	pluginID = strings.TrimSpace(pluginID)
	if pluginID == "" {
		return "", false
	}

	path := strings.TrimSpace(item.Path)
	if path == "" {
		return "", false
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}

	pluginBasePath := resourcePluginBasePath + "/" + pluginID
	if strings.HasPrefix(path, pluginBasePath+"/") {
		path = strings.TrimPrefix(path, pluginBasePath)
	} else if strings.HasPrefix(path, legacyPluginRoutePrefix+"/"+pluginID+"/") {
		path = strings.TrimPrefix(path, legacyPluginRoutePrefix+"/"+pluginID)
	}
	path = strings.TrimRight(path, "/")
	if path == "" {
		return "", false
	}

	fullPath := pluginBasePath + path
	if !strings.HasPrefix(fullPath, pluginBasePath+"/") {
		return "", false
	}
	if strings.ContainsAny(fullPath, " \t\r\n") || strings.Contains(fullPath, ":") || strings.Contains(fullPath, "*") || strings.Contains(fullPath, "..") {
		return "", false
	}
	return fullPath, true
}

func managementRouteKey(method, path string) string {
	return strings.ToUpper(strings.TrimSpace(method)) + " " + strings.TrimSpace(path)
}

// ServeManagementHTTP dispatches an authenticated Management API request to a plugin route.
func (h *Host) ServeManagementHTTP(w http.ResponseWriter, r *http.Request) bool {
	if h == nil || w == nil || r == nil || r.URL == nil {
		return false
	}
	key := managementRouteKey(r.Method, r.URL.Path)
	h.mu.Lock()
	record, okRoute := h.managementRoutes[key]
	h.mu.Unlock()
	if !okRoute || record.route.Handler == nil || h.isPluginFused(record.pluginID) {
		return false
	}

	body, okBody := readManagementHTTPRequestBody(w, r)
	if !okBody {
		return true
	}

	resp, errHandle := h.callManagementHandler(r.Context(), record, pluginapi.ManagementRequest{
		Method:  r.Method,
		Path:    r.URL.Path,
		Headers: cloneHeader(r.Header),
		Query:   cloneValues(r.URL.Query()),
		Body:    bytes.Clone(body),
	})
	if errHandle != nil {
		log.Warnf("pluginhost: management handler %s failed: %v", record.pluginID, errHandle)
		http.Error(w, "plugin management handler failed", http.StatusBadGateway)
		return true
	}
	writeManagementHTTPResponse(w, record.schemaVersion, resp)
	return true
}

// ServeScopedManagementHTTP atomically verifies plugin route ownership, fused state,
// runtime generation, and optional artifact SHA-256 before invoking a plugin management route.
// It never falls back to core Management API handlers or plugin OAuth URL dispatch.
func (h *Host) ServeScopedManagementHTTP(w http.ResponseWriter, r *http.Request, scope ScopedManagementRequest) *ScopedManagementError {
	if h == nil || w == nil || r == nil || r.URL == nil {
		return &ScopedManagementError{
			StatusCode: http.StatusNotFound,
			Code:       ScopedManagementErrRouteNotFound,
			Message:    "plugin management route not found",
		}
	}
	pluginID := strings.TrimSpace(scope.PluginID)
	if !ValidatePluginID(pluginID) {
		return &ScopedManagementError{
			StatusCode: http.StatusBadRequest,
			Code:       ScopedManagementErrInvalidPluginID,
			Message:    "invalid plugin id",
		}
	}
	if !isCanonicalManagementSubpath(scope.Subpath) || (scope.RawSubpath != "" && !isCanonicalManagementSubpath(scope.RawSubpath)) {
		return &ScopedManagementError{
			StatusCode: http.StatusBadRequest,
			Code:       ScopedManagementErrInvalidPath,
			Message:    "invalid plugin management route path",
		}
	}
	if scope.ExpectedGeneration == 0 {
		return &ScopedManagementError{
			StatusCode: http.StatusBadRequest,
			Code:       ScopedManagementErrInvalidGeneration,
			Message:    "valid X-CPA-Plugin-Generation header is required",
		}
	}

	fullPath := managementBasePath + scope.Subpath
	key := managementRouteKey(r.Method, fullPath)
	expectedSHA256 := strings.ToLower(strings.TrimSpace(scope.ExpectedSHA256))

	h.mu.Lock()
	record, errScope := h.resolveScopedManagementRecordLocked(key, r.Method, fullPath, pluginID, scope.ExpectedGeneration, expectedSHA256)
	h.mu.Unlock()
	if errScope != nil {
		return errScope
	}

	body, okBody := readManagementHTTPRequestBody(w, r)
	if !okBody {
		return nil
	}

	headers := cloneHeader(r.Header)
	headers.Del(ScopedManagementHeaderGeneration)
	headers.Del(ScopedManagementHeaderSHA256)

	resp, errScope, errHandle := h.callScopedManagementHandler(r.Context(), record, pluginID, scope.ExpectedGeneration, expectedSHA256, pluginapi.ManagementRequest{
		Method:  r.Method,
		Path:    fullPath,
		Headers: headers,
		Query:   cloneValues(r.URL.Query()),
		Body:    bytes.Clone(body),
	})
	if errScope != nil {
		return errScope
	}
	if errHandle != nil {
		log.Warnf("pluginhost: scoped management handler %s failed: %v", record.pluginID, errHandle)
		http.Error(w, "plugin management handler failed", http.StatusBadGateway)
		return nil
	}
	writeManagementHTTPResponse(w, record.schemaVersion, resp)
	return nil
}

func (h *Host) resolveScopedManagementRecordLocked(key, method, fullPath, pluginID string, expectedGeneration uint64, expectedSHA256 string) (managementRouteRecord, *ScopedManagementError) {
	if !isScopedManagementMethodAllowed(method) || isPluginAuthURLManagementPath(fullPath) || IsReservedManagementRoute(h.reservedManagementRoutes, method, fullPath) {
		return managementRouteRecord{}, &ScopedManagementError{
			StatusCode: http.StatusNotFound,
			Code:       ScopedManagementErrRouteNotFound,
			Message:    "plugin management route not found",
		}
	}
	record, okRoute := h.managementRoutes[key]
	if !okRoute {
		if h.isPluginFusedLocked(pluginID) {
			return managementRouteRecord{}, &ScopedManagementError{
				StatusCode: http.StatusConflict,
				Code:       ScopedManagementErrPluginFused,
				Message:    "plugin is fused",
			}
		}
		return managementRouteRecord{}, &ScopedManagementError{
			StatusCode: http.StatusNotFound,
			Code:       ScopedManagementErrRouteNotFound,
			Message:    "plugin management route not found",
		}
	}
	if record.pluginID != pluginID {
		return managementRouteRecord{}, &ScopedManagementError{
			StatusCode: http.StatusConflict,
			Code:       ScopedManagementErrRouteOwnerMismatch,
			Message:    "plugin management route belongs to another plugin",
		}
	}
	if h.isPluginFusedLocked(record.pluginID) {
		return managementRouteRecord{}, &ScopedManagementError{
			StatusCode: http.StatusConflict,
			Code:       ScopedManagementErrPluginFused,
			Message:    "plugin is fused",
		}
	}
	lp := h.loaded[record.pluginID]
	if lp == nil || !h.pluginIdentityCurrentLocked(record.pluginID, record.path, record.version) {
		return managementRouteRecord{}, &ScopedManagementError{
			StatusCode: http.StatusConflict,
			Code:       ScopedManagementErrGenerationMismatch,
			Message:    "plugin runtime instance changed",
		}
	}
	if lp.runtimeGeneration == 0 || lp.runtimeGeneration != expectedGeneration || record.runtimeGeneration != expectedGeneration {
		return managementRouteRecord{}, &ScopedManagementError{
			StatusCode: http.StatusConflict,
			Code:       ScopedManagementErrGenerationMismatch,
			Message:    "plugin runtime generation mismatch",
		}
	}
	if expectedSHA256 != "" {
		activeDigest := strings.ToLower(strings.TrimSpace(lp.artifactSHA256))
		recordDigest := strings.ToLower(strings.TrimSpace(record.artifactSHA256))
		if activeDigest == "" || activeDigest != expectedSHA256 || (recordDigest != "" && recordDigest != expectedSHA256) {
			return managementRouteRecord{}, &ScopedManagementError{
				StatusCode: http.StatusConflict,
				Code:       ScopedManagementErrArtifactMismatch,
				Message:    "plugin artifact SHA-256 mismatch",
			}
		}
	}
	if record.route.Handler == nil {
		return managementRouteRecord{}, &ScopedManagementError{
			StatusCode: http.StatusNotFound,
			Code:       ScopedManagementErrRouteNotFound,
			Message:    "plugin management route not found",
		}
	}
	return record, nil
}

func (h *Host) callScopedManagementHandler(
	ctx context.Context,
	record managementRouteRecord,
	pluginID string,
	expectedGeneration uint64,
	expectedSHA256 string,
	req pluginapi.ManagementRequest,
) (resp pluginapi.ManagementResponse, errScope *ScopedManagementError, err error) {
	if h == nil || record.route.Handler == nil {
		return pluginapi.ManagementResponse{}, &ScopedManagementError{
			StatusCode: http.StatusNotFound,
			Code:       ScopedManagementErrRouteNotFound,
			Message:    "plugin management route not found",
		}, nil
	}
	key := managementRouteKey(req.Method, req.Path)
	h.mu.Lock()
	currentRecord, errCurrent := h.resolveScopedManagementRecordLocked(key, req.Method, req.Path, pluginID, expectedGeneration, expectedSHA256)
	h.mu.Unlock()
	if errCurrent != nil {
		return pluginapi.ManagementResponse{}, errCurrent, nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePluginForGeneration(currentRecord.pluginID, currentRecord.runtimeGeneration, "ManagementHandler.HandleManagement", recovered)
			resp = pluginapi.ManagementResponse{}
			errScope = nil
			err = fmt.Errorf("management handler panic: %v", recovered)
		}
	}()
	resp, err = currentRecord.route.Handler.HandleManagement(ctx, req)
	return resp, nil, err
}

func readManagementHTTPRequestBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	var body []byte
	if r.Body != nil {
		var errRead error
		body, errRead = io.ReadAll(r.Body)
		if errRead != nil {
			status := http.StatusBadRequest
			var maxBytesErr *http.MaxBytesError
			if errors.As(errRead, &maxBytesErr) {
				status = http.StatusRequestEntityTooLarge
			}
			http.Error(w, "failed to read plugin management request body", status)
			return nil, false
		}
		if errClose := r.Body.Close(); errClose != nil {
			log.Warnf("pluginhost: failed to close plugin management request body: %v", errClose)
		}
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return body, true
}

func writeManagementHTTPResponse(w http.ResponseWriter, schemaVersion uint32, resp pluginapi.ManagementResponse) {
	if managementResponseEscapesHTML(schemaVersion) {
		resp.Body = escapeManagementResponseBody(resp)
	}
	for keyHeader, values := range resp.Headers {
		for _, value := range values {
			w.Header().Add(keyHeader, value)
		}
	}
	statusCode := resp.StatusCode
	if statusCode == 0 {
		statusCode = http.StatusOK
	}
	w.WriteHeader(statusCode)
	if _, errWrite := w.Write(resp.Body); errWrite != nil {
		log.Warnf("pluginhost: failed to write plugin management response: %v", errWrite)
	}
}

// ServeResourceHTTP dispatches an unauthenticated browser-navigable resource request to a plugin route.
func (h *Host) ServeResourceHTTP(w http.ResponseWriter, r *http.Request) bool {
	if h == nil || w == nil || r == nil || r.URL == nil {
		return false
	}
	if !strings.EqualFold(r.Method, http.MethodGet) {
		return false
	}
	key := managementRouteKey(http.MethodGet, r.URL.Path)
	h.mu.Lock()
	record, okRoute := h.resourceRoutes[key]
	h.mu.Unlock()
	if !okRoute || record.route.Handler == nil || h.isPluginFused(record.pluginID) {
		return false
	}

	resp, errHandle := h.callResourceHandler(r.Context(), record, pluginapi.ManagementRequest{
		Method:  http.MethodGet,
		Path:    r.URL.Path,
		Headers: cloneHeader(r.Header),
		Query:   cloneValues(r.URL.Query()),
	})
	if errHandle != nil {
		log.Warnf("pluginhost: resource handler %s failed: %v", record.pluginID, errHandle)
		http.Error(w, "plugin resource handler failed", http.StatusBadGateway)
		return true
	}

	for keyHeader, values := range resp.Headers {
		for _, value := range values {
			w.Header().Add(keyHeader, value)
		}
	}
	statusCode := resp.StatusCode
	if statusCode == 0 {
		statusCode = http.StatusOK
	}
	w.WriteHeader(statusCode)
	if _, errWrite := w.Write(resp.Body); errWrite != nil {
		log.Warnf("pluginhost: failed to write plugin resource response: %v", errWrite)
	}
	return true
}

func (h *Host) callManagementHandler(ctx context.Context, record managementRouteRecord, req pluginapi.ManagementRequest) (resp pluginapi.ManagementResponse, err error) {
	if h == nil || record.route.Handler == nil || h.isPluginFused(record.pluginID) || !h.pluginIdentityCurrent(record.pluginID, record.path, record.version) {
		return pluginapi.ManagementResponse{}, nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePluginForGeneration(record.pluginID, record.runtimeGeneration, "ManagementHandler.HandleManagement", recovered)
			resp = pluginapi.ManagementResponse{}
			err = fmt.Errorf("management handler panic: %v", recovered)
		}
	}()
	return record.route.Handler.HandleManagement(ctx, req)
}

func escapeManagementResponseBody(resp pluginapi.ManagementResponse) []byte {
	body, okEscaped := htmlsanitize.JSONBodyIfLikely(resp.Body, resp.Headers.Get("Content-Type"))
	if !okEscaped {
		return resp.Body
	}
	return body
}

func managementResponseEscapesHTML(schemaVersion uint32) bool {
	return schemaVersion < pluginabi.SchemaVersionRawManagementResponse
}

func (h *Host) callResourceHandler(ctx context.Context, record resourceRouteRecord, req pluginapi.ManagementRequest) (resp pluginapi.ManagementResponse, err error) {
	if h == nil || record.route.Handler == nil || h.isPluginFused(record.pluginID) || !h.pluginIdentityCurrent(record.pluginID, record.path, record.version) {
		return pluginapi.ManagementResponse{}, nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(record.pluginID, "ResourceHandler.HandleManagement", recovered)
			resp = pluginapi.ManagementResponse{}
			err = fmt.Errorf("resource handler panic: %v", recovered)
		}
	}()
	return record.route.Handler.HandleManagement(ctx, req)
}
