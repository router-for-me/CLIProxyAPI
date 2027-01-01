package management

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/htmlsanitize"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

type pluginListResponse struct {
	PluginsEnabled bool              `json:"plugins_enabled"`
	PluginsDir     string            `json:"plugins_dir"`
	Plugins        []pluginListEntry `json:"plugins"`
}

type pluginListEntry struct {
	ID                   string                         `json:"id"`
	Path                 string                         `json:"path"`
	Configured           bool                           `json:"configured"`
	Registered           bool                           `json:"registered"`
	Priority             *int                           `json:"priority,omitempty"`
	Fused                *bool                          `json:"fused,omitempty"`
	ArtifactSHA256       string                         `json:"artifact_sha256,omitempty"`
	RuntimeGeneration    *uint64                        `json:"runtime_generation,omitempty"`
	Enabled              bool                           `json:"enabled"`
	EffectiveEnabled     bool                           `json:"effective_enabled"`
	SupportsOAuth        bool                           `json:"supports_oauth"`
	OAuthProvider        string                         `json:"oauth_provider"`
	OAuthProviders       []string                       `json:"oauth_providers,omitempty"`
	OAuthProviderEntries []pluginOAuthProviderEntryInfo `json:"oauth_provider_entries,omitempty"`
	SupportsQuota        bool                           `json:"supports_quota"`
	QuotaProvider        string                         `json:"quota_provider,omitempty"`
	Logo                 string                         `json:"logo"`
	ConfigFields         []pluginConfigFieldInfo        `json:"config_fields"`
	Menus                []pluginMenuInfo               `json:"menus"`
	ManagementRoutes     *[]pluginManagementRouteInfo   `json:"management_routes,omitempty"`
	Metadata             *pluginMetadataInfo            `json:"metadata"`
}

type pluginMetadataInfo struct {
	Name             string                  `json:"name"`
	Version          string                  `json:"version"`
	Author           string                  `json:"author"`
	GitHubRepository string                  `json:"github_repository"`
	Logo             string                  `json:"logo"`
	ConfigFields     []pluginConfigFieldInfo `json:"config_fields"`
}

type pluginConfigFieldInfo struct {
	Default     any      `json:"default"`
	Name        string   `json:"name"`
	Type        string   `json:"type"`
	EnumValues  []string `json:"enum_values"`
	Description string   `json:"description"`
}

type pluginOAuthProviderEntryInfo struct {
	Identifier string `json:"identifier"`
	Name       string `json:"name"`
	Logo       string `json:"logo"`
}

type pluginMenuInfo struct {
	Path        string `json:"path"`
	Menu        string `json:"menu"`
	Description string `json:"description"`
}

type pluginManagementRouteInfo struct {
	Method string `json:"method"`
	Path   string `json:"path"`
}

// ListPlugins returns discovered, configured, and registered plugin entries.
func (h *Handler) ListPlugins(c *gin.Context) {
	if h == nil || h.cfg == nil {
		c.JSON(http.StatusOK, pluginListResponse{
			PluginsDir: "plugins",
			Plugins:    []pluginListEntry{},
		})
		return
	}

	h.mu.Lock()
	pluginsEnabled := h.cfg.Plugins.Enabled
	pluginsDir := normalizedPluginsDir(h.cfg.Plugins.Dir)
	configs := make(map[string]config.PluginInstanceConfig, len(h.cfg.Plugins.Configs))
	for id, item := range h.cfg.Plugins.Configs {
		configs[id] = item
	}
	host := h.pluginHost
	h.mu.Unlock()

	resolvedPluginsDir, errResolvePluginsDir := config.ResolvePluginsDir(pluginsDir)
	if errResolvePluginsDir != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "plugin_directory_invalid", "message": errResolvePluginsDir.Error()})
		return
	}
	pluginsDir = resolvedPluginsDir
	entries := make(map[string]pluginListEntry)
	files, errDiscover := pluginhost.DiscoverPluginFiles(pluginsDir, pluginStoreDesiredVersions(configs))
	if errDiscover != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "plugin_discovery_failed", "message": errDiscover.Error()})
		return
	}
	for _, file := range files {
		entries[file.ID] = pluginListEntry{
			ID:           htmlsanitize.String(file.ID),
			Path:         htmlsanitize.String(file.Path),
			Enabled:      false,
			ConfigFields: []pluginConfigFieldInfo{},
			Menus:        []pluginMenuInfo{},
		}
	}
	for id, item := range configs {
		entry := entries[id]
		entry.ID = htmlsanitize.String(id)
		entry.Configured = true
		entry.Enabled = pluginInstanceEnabled(item)
		if entry.ConfigFields == nil {
			entry.ConfigFields = []pluginConfigFieldInfo{}
		}
		if entry.Menus == nil {
			entry.Menus = []pluginMenuInfo{}
		}
		entries[id] = entry
	}
	v8Request := isManagementV8PluginsRequest(c)
	if host != nil {
		for _, info := range host.RegisteredPlugins() {
			entry := entries[info.ID]
			entry.ID = htmlsanitize.String(info.ID)
			entry.Registered = true
			if v8Request {
				// Expose runtime snapshot identity and active routes on v8; the deprecated v0 route keeps its frozen response shape.
				priority := info.Priority
				entry.Priority = &priority
				fused := info.Fused
				entry.Fused = &fused
				entry.ArtifactSHA256 = info.ArtifactSHA256
				if info.RuntimeGeneration > 0 {
					generation := info.RuntimeGeneration
					entry.RuntimeGeneration = &generation
				}
				routes := pluginManagementRoutes(info.ManagementRoutes)
				entry.ManagementRoutes = &routes
			}
			entry.SupportsOAuth = info.SupportsOAuth
			entry.OAuthProvider = htmlsanitize.String(info.OAuthProvider)
			entry.OAuthProviders = pluginOAuthProviders(info.OAuthProviders)
			entry.OAuthProviderEntries = pluginOAuthProviderEntries(info.OAuthProviderEntries)
			entry.SupportsQuota = info.SupportsQuota
			entry.QuotaProvider = htmlsanitize.String(info.QuotaProvider)
			entry.Logo = htmlsanitize.String(info.Metadata.Logo)
			entry.ConfigFields = pluginConfigFields(info.Metadata.ConfigFields)
			entry.Menus = pluginMenus(info.Menus)
			entry.Metadata = pluginMetadata(info.Metadata)
			entries[info.ID] = entry
		}
	}

	ids := make([]string, 0, len(entries))
	for id := range entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]pluginListEntry, 0, len(ids))
	for _, id := range ids {
		entry := entries[id]
		entry.EffectiveEnabled = pluginsEnabled && entry.Enabled && entry.Registered
		if v8Request && entry.ManagementRoutes != nil && !entry.EffectiveEnabled {
			emptyRoutes := []pluginManagementRouteInfo{}
			entry.ManagementRoutes = &emptyRoutes
		}
		if entry.ConfigFields == nil {
			entry.ConfigFields = []pluginConfigFieldInfo{}
		}
		if entry.Menus == nil {
			entry.Menus = []pluginMenuInfo{}
		}
		out = append(out, entry)
	}

	c.JSON(http.StatusOK, pluginListResponse{
		PluginsEnabled: pluginsEnabled,
		PluginsDir:     htmlsanitize.String(pluginsDir),
		Plugins:        out,
	})
}

func isManagementV8PluginsRequest(c *gin.Context) bool {
	if c == nil {
		return false
	}
	if c.GetBool(ConfigV8ContextKey) {
		return true
	}
	return c.Request != nil && c.Request.URL != nil &&
		(c.Request.URL.Path == "/v8/management/plugins" || c.Request.URL.Path == "/v8/management/plugins/")
}

// InvokePluginManagementRoute atomically dispatches a v8 plugin-scoped management route
// without falling back to core Management API handlers or plugin OAuth URL dispatch.
func (h *Handler) InvokePluginManagementRoute(c *gin.Context) {
	id, okID := pluginIDFromRequest(c)
	if !okID {
		return
	}
	if h == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": pluginhost.ScopedManagementErrRouteNotFound, "message": "plugin management route not found"})
		return
	}

	genValues := c.Request.Header.Values(pluginhost.ScopedManagementHeaderGeneration)
	if len(genValues) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "missing_plugin_generation", "message": "X-CPA-Plugin-Generation header is required"})
		return
	}
	if len(genValues) > 1 {
		c.JSON(http.StatusBadRequest, gin.H{"error": pluginhost.ScopedManagementErrInvalidGeneration, "message": "duplicate X-CPA-Plugin-Generation header"})
		return
	}
	expectedGeneration, errParseGen := strconv.ParseUint(strings.TrimSpace(genValues[0]), 10, 64)
	if errParseGen != nil || expectedGeneration == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": pluginhost.ScopedManagementErrInvalidGeneration, "message": "invalid X-CPA-Plugin-Generation header"})
		return
	}

	var expectedSHA256 string
	shaValues := c.Request.Header.Values(pluginhost.ScopedManagementHeaderSHA256)
	if len(shaValues) > 1 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_plugin_sha256", "message": "duplicate X-CPA-Plugin-SHA256 header"})
		return
	}
	if len(shaValues) == 1 {
		expectedSHA256 = strings.ToLower(strings.TrimSpace(shaValues[0]))
		if !isValidSHA256Hex(expectedSHA256) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_plugin_sha256", "message": "X-CPA-Plugin-SHA256 header must be a 64-character hex SHA-256 digest"})
			return
		}
	}

	h.mu.Lock()
	host := h.pluginHost
	cfg := h.cfg
	configEnabled := false
	if cfg != nil && cfg.Plugins.Enabled {
		if item, exists := cfg.Plugins.Configs[id]; exists {
			configEnabled = pluginInstanceEnabled(item)
		}
	}
	h.mu.Unlock()
	if host == nil || !configEnabled {
		c.JSON(http.StatusNotFound, gin.H{"error": pluginhost.ScopedManagementErrRouteNotFound, "message": "plugin management route not found"})
		return
	}

	rawPath := c.Request.URL.RawPath
	if rawPath == "" && strings.HasPrefix(c.Request.RequestURI, "/") {
		rawPath, _, _ = strings.Cut(c.Request.RequestURI, "?")
	}
	rawSubpath, okRawSubpath := extractScopedManagementRawSubpath(id, rawPath)
	if !okRawSubpath {
		c.JSON(http.StatusBadRequest, gin.H{"error": pluginhost.ScopedManagementErrInvalidPath, "message": "invalid plugin management route path"})
		return
	}
	errScoped := host.ServeScopedManagementHTTP(c.Writer, c.Request, pluginhost.ScopedManagementRequest{
		PluginID:           id,
		Subpath:            c.Param("subpath"),
		RawSubpath:         rawSubpath,
		ExpectedGeneration: expectedGeneration,
		ExpectedSHA256:     expectedSHA256,
	})
	if errScoped != nil {
		c.JSON(errScoped.StatusCode, gin.H{"error": errScoped.Code, "message": errScoped.Message})
	}
}

// RefreshPluginModels handles POST /v8/management/plugins/:id/models/refresh.
// It re-registers only the target plugin's static and per-auth models and refreshes
// scheduler state without modifying config.yaml, restarting plugin processes, or
// triggering upstream OAuth token refreshes.
func (h *Handler) RefreshPluginModels(c *gin.Context) {
	id, okID := pluginIDFromRequest(c)
	if !okID {
		return
	}
	res, statusCode, errCode, errMsg := h.refreshSinglePluginModels(c, id)
	if statusCode != http.StatusOK {
		c.JSON(statusCode, gin.H{"error": errCode, "message": errMsg})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"status":            "ok",
		"plugin_id":         res.PluginID,
		"refreshed_auths":   res.RefreshedAuths,
		"registered_models": res.RegisteredModels,
	})
}

func (h *Handler) validatePluginForModelRefresh(id string) (PluginModelRefreshFunc, int, string, string) {
	if h == nil {
		return nil, http.StatusNotFound, "plugin_not_found", "plugin not found or disabled"
	}
	h.mu.Lock()
	cfg := h.cfg
	host := h.pluginHost
	refreshHook := h.pluginModelRefreshHook
	pluginsEnabled := cfg != nil && cfg.Plugins.Enabled
	item, configured := config.PluginInstanceConfig{}, false
	if cfg != nil {
		item, configured = cfg.Plugins.Configs[id]
	}
	h.mu.Unlock()

	if !pluginsEnabled || host == nil {
		return nil, http.StatusNotFound, "plugin_not_found", "plugin not found or disabled"
	}
	if configured && !pluginInstanceEnabled(item) {
		return nil, http.StatusNotFound, "plugin_not_found", "plugin not found or disabled"
	}
	registered, fused := host.PluginStatus(id)
	if !configured && !registered && !fused {
		return nil, http.StatusNotFound, "plugin_not_found", "plugin not found or disabled"
	}
	if fused {
		return nil, http.StatusConflict, pluginhost.ScopedManagementErrPluginFused, "plugin is fused"
	}
	if !registered {
		return nil, http.StatusNotFound, "plugin_not_found", "plugin not found or disabled"
	}
	if refreshHook == nil {
		return nil, http.StatusServiceUnavailable, "plugin_model_refresh_unavailable", "plugin model refresh is unavailable"
	}
	return refreshHook, http.StatusOK, "", ""
}

func (h *Handler) refreshSinglePluginModels(c *gin.Context, id string) (pluginhost.PluginModelRefreshResult, int, string, string) {
	refreshHook, statusCode, errCode, errMsg := h.validatePluginForModelRefresh(id)
	if statusCode != http.StatusOK {
		return pluginhost.PluginModelRefreshResult{}, statusCode, errCode, errMsg
	}
	res, errRefresh := refreshHook(c.Request.Context(), id)
	if errRefresh != nil {
		switch {
		case errors.Is(errRefresh, pluginhost.ErrInvalidPluginID):
			return pluginhost.PluginModelRefreshResult{}, http.StatusBadRequest, "invalid_plugin_id", "invalid plugin id"
		case errors.Is(errRefresh, pluginhost.ErrPluginNotFound):
			return pluginhost.PluginModelRefreshResult{}, http.StatusNotFound, "plugin_not_found", "plugin not found or disabled"
		case errors.Is(errRefresh, pluginhost.ErrPluginFused):
			return pluginhost.PluginModelRefreshResult{}, http.StatusConflict, pluginhost.ScopedManagementErrPluginFused, "plugin is fused"
		default:
			status := clienterror.HTTPStatusFromErrorOr(errRefresh, http.StatusBadGateway)
			return pluginhost.PluginModelRefreshResult{}, status, "plugin_model_refresh_failed", errRefresh.Error()
		}
	}
	return res, http.StatusOK, "", ""
}

func isValidSHA256Hex(digest string) bool {
	if len(digest) != 64 {
		return false
	}
	for i := 0; i < len(digest); i++ {
		ch := digest[i]
		if (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') {
			continue
		}
		return false
	}
	return true
}

func extractScopedManagementRawSubpath(pluginID, rawPath string) (string, bool) {
	if rawPath == "" {
		return "", true
	}
	if !utf8.ValidString(rawPath) {
		return "", false
	}
	for _, r := range rawPath {
		if r <= 0x20 || r == 0x7f || unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", false
		}
		switch r {
		case '%', '\\', ';', '?', '#':
			return "", false
		}
	}
	prefix := "/v8/management/plugin-routes/" + pluginID
	if !strings.HasPrefix(rawPath, prefix+"/") {
		return "", false
	}
	return rawPath[len(prefix):], true
}

// GetPluginConfig returns the preserved plugins.configs.<id> object as JSON.
func (h *Handler) GetPluginConfig(c *gin.Context) {
	id, okID := pluginIDFromRequest(c)
	if !okID {
		return
	}
	if h == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "plugin_not_found", "message": "plugin not found"})
		return
	}

	h.mu.Lock()
	if h.cfg == nil {
		h.mu.Unlock()
		c.JSON(http.StatusNotFound, gin.H{"error": "plugin_not_found", "message": "plugin not found"})
		return
	}
	item, configured := h.cfg.Plugins.Configs[id]
	pluginsDir := normalizedPluginsDir(h.cfg.Plugins.Dir)
	host := h.pluginHost
	h.mu.Unlock()

	if configured {
		body, errBody := pluginConfigJSONObject(item)
		if errBody != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "plugin_config_encode_failed", "message": errBody.Error()})
			return
		}
		c.JSON(http.StatusOK, body)
		return
	}

	if pluginRegistered(host, id) {
		c.JSON(http.StatusOK, gin.H{})
		return
	}
	resolvedPluginsDir, errResolvePluginsDir := config.ResolvePluginsDir(pluginsDir)
	if errResolvePluginsDir != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "plugin_directory_invalid", "message": errResolvePluginsDir.Error()})
		return
	}
	discovered, errDiscover := pluginDiscovered(resolvedPluginsDir, id)
	if errDiscover != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "plugin_discovery_failed", "message": errDiscover.Error()})
		return
	}
	if discovered {
		c.JSON(http.StatusOK, gin.H{})
		return
	}

	c.JSON(http.StatusNotFound, gin.H{"error": "plugin_not_found", "message": "plugin not found"})
}

// PatchPluginEnabled updates plugins.configs.<id>.enabled without touching plugins.enabled.
func (h *Handler) PatchPluginEnabled(c *gin.Context) {
	id, okID := pluginIDFromRequest(c)
	if !okID {
		return
	}
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if errBindJSON := c.ShouldBindJSON(&body); errBindJSON != nil || body.Enabled == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_body", "message": "enabled is required"})
		return
	}

	h.mu.Lock()
	ensurePluginConfigMap(h.cfg)
	item := h.cfg.Plugins.Configs[id]
	node := pluginConfigNode(item)
	setYAMLMappingValue(node, "enabled", boolYAMLNode(*body.Enabled))
	updated, errConfig := pluginInstanceConfigFromNode(node)
	if errConfig != nil {
		h.mu.Unlock()
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_config", "message": errConfig.Error()})
		return
	}
	h.cfg.Plugins.Configs[id] = updated
	cfgSnapshot, okSnapshot := h.saveConfigAndSnapshotLocked(c)
	h.mu.Unlock()
	if !okSnapshot {
		return
	}

	h.reloadConfigAfterManagementSaveAsync(c.Request.Context(), cfgSnapshot)
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

// PutPluginConfig replaces plugins.configs.<id> with the request object.
func (h *Handler) PutPluginConfig(c *gin.Context) {
	id, okID := pluginIDFromRequest(c)
	if !okID {
		return
	}
	body, okBody := readPluginConfigObject(c)
	if !okBody {
		return
	}
	node, errNode := yamlNodeFromJSONObject(body)
	if errNode != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_body", "message": errNode.Error()})
		return
	}
	updated, errConfig := pluginInstanceConfigFromNode(node)
	if errConfig != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_config", "message": errConfig.Error()})
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	ensurePluginConfigMap(h.cfg)
	h.cfg.Plugins.Configs[id] = updated
	h.persistLocked(c)
}

// PatchPluginConfig shallow-merges plugins.configs.<id> with the request object.
func (h *Handler) PatchPluginConfig(c *gin.Context) {
	id, okID := pluginIDFromRequest(c)
	if !okID {
		return
	}
	body, okBody := readPluginConfigObject(c)
	if !okBody {
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	ensurePluginConfigMap(h.cfg)
	node := pluginConfigNode(h.cfg.Plugins.Configs[id])
	keys := make([]string, 0, len(body))
	for key := range body {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		value := body[key]
		if value == nil {
			deleteYAMLMappingKey(node, key)
			continue
		}
		valueNode, errNode := yamlNodeFromJSONValue(value)
		if errNode != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_body", "message": errNode.Error()})
			return
		}
		setYAMLMappingValue(node, key, valueNode)
	}
	updated, errConfig := pluginInstanceConfigFromNode(node)
	if errConfig != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_config", "message": errConfig.Error()})
		return
	}
	h.cfg.Plugins.Configs[id] = updated
	h.persistLocked(c)
}

// DeletePlugin removes the selected local plugin file and its saved config.
func (h *Handler) DeletePlugin(c *gin.Context) {
	id, okID := pluginIDFromRequest(c)
	if !okID {
		return
	}
	if h == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "plugin_not_found", "message": "plugin not found"})
		return
	}

	h.mu.Lock()
	if h.cfg == nil {
		h.mu.Unlock()
		c.JSON(http.StatusNotFound, gin.H{"error": "plugin_not_found", "message": "plugin not found"})
		return
	}
	pluginsDir := normalizedPluginsDir(h.cfg.Plugins.Dir)
	item, configured := h.cfg.Plugins.Configs[id]
	host := h.pluginHost
	h.mu.Unlock()

	resolvedPluginsDir, errResolvePluginsDir := config.ResolvePluginsDir(pluginsDir)
	if errResolvePluginsDir != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "plugin_directory_invalid", "message": errResolvePluginsDir.Error()})
		return
	}
	pluginsDir = resolvedPluginsDir
	var desiredVersions map[string]string
	if configured {
		desiredVersions = pluginStoreDesiredVersions(map[string]config.PluginInstanceConfig{id: item})
	}
	path, errPath := pluginFilePath(pluginsDir, id, desiredVersions)
	if errPath != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "plugin_discovery_failed", "message": errPath.Error()})
		return
	}
	if path == "" && !configured {
		c.JSON(http.StatusNotFound, gin.H{"error": "plugin_not_found", "message": "plugin not found"})
		return
	}

	if pluginBusy(host, id) && (host == nil || !host.UnloadPlugin(id)) && pluginBusy(host, id) {
		c.JSON(http.StatusConflict, gin.H{
			"error":            "plugin_delete_requires_restart",
			"message":          "loaded plugin cannot be deleted while the server is running",
			"restart_required": true,
		})
		return
	}

	fileDeleted := false
	if path != "" {
		if errRemove := os.Remove(path); errRemove != nil {
			if !errors.Is(errRemove, os.ErrNotExist) {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "plugin_delete_failed", "message": errRemove.Error()})
				return
			}
		} else {
			fileDeleted = true
		}
	}

	h.mu.Lock()
	delete(h.cfg.Plugins.Configs, id)
	if configured {
		if errSave := config.SaveConfigPreserveComments(h.configFilePath, h.cfg, c.GetBool(ConfigV8ContextKey)); errSave != nil {
			h.mu.Unlock()
			c.JSON(http.StatusInternalServerError, gin.H{
				"error":        "config_save_failed",
				"message":      fmt.Sprintf("plugin deleted but saving config failed: %s", errSave.Error()),
				"file_deleted": fileDeleted,
				"path":         path,
			})
			return
		}
	}
	cfgSnapshot := h.reloadSnapshotConfigLocked()
	h.mu.Unlock()

	h.reloadConfigAfterManagementSaveAsync(c.Request.Context(), cfgSnapshot)
	c.JSON(http.StatusOK, gin.H{
		"status":             "deleted",
		"id":                 htmlsanitize.String(id),
		"path":               htmlsanitize.String(path),
		"file_deleted":       fileDeleted,
		"configured_removed": configured,
		"restart_required":   false,
	})
}

func normalizedPluginsDir(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return "plugins"
	}
	return dir
}

func pluginInstanceEnabled(item config.PluginInstanceConfig) bool {
	if item.Enabled == nil {
		return false
	}
	return *item.Enabled
}

func pluginRegistered(host *pluginhost.Host, id string) bool {
	if host == nil {
		return false
	}
	for _, info := range host.RegisteredPlugins() {
		if info.ID == id {
			return true
		}
	}
	return false
}

func pluginDiscovered(pluginsDir string, id string) (bool, error) {
	files, errDiscover := pluginhost.DiscoverPluginFiles(pluginsDir)
	if errDiscover != nil {
		return false, errDiscover
	}
	for _, file := range files {
		if file.ID == id {
			return true, nil
		}
	}
	return false, nil
}

func pluginFilePath(pluginsDir string, id string, desiredVersions ...map[string]string) (string, error) {
	files, errDiscover := pluginhost.DiscoverPluginFiles(pluginsDir, desiredVersions...)
	if errDiscover != nil {
		return "", errDiscover
	}
	for _, file := range files {
		if file.ID == id {
			return file.Path, nil
		}
	}
	return "", nil
}

func pluginConfigFields(fields []pluginapi.ConfigField) []pluginConfigFieldInfo {
	out := make([]pluginConfigFieldInfo, 0, len(fields))
	for _, field := range fields {
		out = append(out, pluginConfigFieldInfo{
			Name:        htmlsanitize.String(field.Name),
			Type:        htmlsanitize.String(string(field.Type)),
			Default:     htmlsanitize.JSONValue(field.Default),
			EnumValues:  htmlsanitize.Strings(field.EnumValues),
			Description: htmlsanitize.String(field.Description),
		})
	}
	return out
}

func pluginOAuthProviders(providers []string) []string {
	if len(providers) == 0 {
		return nil
	}
	return htmlsanitize.Strings(providers)
}

func pluginOAuthProviderEntries(entries []pluginapi.AuthProviderEntry) []pluginOAuthProviderEntryInfo {
	if len(entries) == 0 {
		return nil
	}
	out := make([]pluginOAuthProviderEntryInfo, 0, len(entries))
	for _, entry := range entries {
		out = append(out, pluginOAuthProviderEntryInfo{
			Identifier: htmlsanitize.String(entry.Identifier),
			Name:       htmlsanitize.String(entry.Name),
			Logo:       htmlsanitize.String(entry.Logo),
		})
	}
	return out
}

func pluginMenus(menus []pluginhost.RegisteredPluginMenu) []pluginMenuInfo {
	out := make([]pluginMenuInfo, 0, len(menus))
	for _, menu := range menus {
		out = append(out, pluginMenuInfo{
			Path:        htmlsanitize.String(menu.Path),
			Menu:        htmlsanitize.String(menu.Menu),
			Description: htmlsanitize.String(menu.Description),
		})
	}
	return out
}

func pluginManagementRoutes(routes []pluginhost.RegisteredPluginManagementRoute) []pluginManagementRouteInfo {
	out := make([]pluginManagementRouteInfo, 0, len(routes))
	for _, route := range routes {
		out = append(out, pluginManagementRouteInfo{
			Method: route.Method,
			Path:   route.Path,
		})
	}
	return out
}

func pluginMetadata(meta pluginapi.Metadata) *pluginMetadataInfo {
	return &pluginMetadataInfo{
		Name:             htmlsanitize.String(meta.Name),
		Version:          htmlsanitize.String(meta.Version),
		Author:           htmlsanitize.String(meta.Author),
		GitHubRepository: htmlsanitize.String(meta.GitHubRepository),
		Logo:             htmlsanitize.String(meta.Logo),
		ConfigFields:     pluginConfigFields(meta.ConfigFields),
	}
}

func pluginIDFromRequest(c *gin.Context) (string, bool) {
	id := strings.TrimSpace(c.Param("id"))
	if !pluginhost.ValidatePluginID(id) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_plugin_id", "message": "invalid plugin id"})
		return "", false
	}
	return id, true
}

func readPluginConfigObject(c *gin.Context) (map[string]any, bool) {
	decoder := json.NewDecoder(c.Request.Body)
	decoder.UseNumber()
	var body map[string]any
	if errDecode := decoder.Decode(&body); errDecode != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_body", "message": errDecode.Error()})
		return nil, false
	}
	if body == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_body", "message": "body must be a JSON object"})
		return nil, false
	}
	return body, true
}

func ensurePluginConfigMap(cfg *config.Config) {
	if cfg == nil {
		return
	}
	cfg.NormalizePluginsConfig()
}

func pluginConfigNode(item config.PluginInstanceConfig) *yaml.Node {
	if item.Raw.Kind == yaml.MappingNode {
		return cloneYAMLNode(&item.Raw)
	}
	node := emptyYAMLMappingNode()
	if item.Enabled != nil {
		setYAMLMappingValue(node, "enabled", boolYAMLNode(*item.Enabled))
	}
	if item.Priority != 0 {
		setYAMLMappingValue(node, "priority", intYAMLNode(item.Priority))
	}
	return node
}

func pluginConfigJSONObject(item config.PluginInstanceConfig) (map[string]any, error) {
	value, errValue := yamlNodeToJSONValue(pluginConfigNode(item))
	if errValue != nil {
		return nil, errValue
	}
	body, ok := value.(map[string]any)
	if !ok || body == nil {
		return map[string]any{}, nil
	}
	return body, nil
}

func pluginInstanceConfigFromNode(node *yaml.Node) (config.PluginInstanceConfig, error) {
	if node == nil {
		node = emptyYAMLMappingNode()
	}
	var item config.PluginInstanceConfig
	if errDecode := node.Decode(&item); errDecode != nil {
		return config.PluginInstanceConfig{}, errDecode
	}
	return item, nil
}

func yamlNodeFromJSONObject(body map[string]any) (*yaml.Node, error) {
	node := emptyYAMLMappingNode()
	keys := make([]string, 0, len(body))
	for key := range body {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		valueNode, errNode := yamlNodeFromJSONValue(body[key])
		if errNode != nil {
			return nil, fmt.Errorf("%s: %w", key, errNode)
		}
		setYAMLMappingValue(node, key, valueNode)
	}
	return node, nil
}

func yamlNodeFromJSONValue(value any) (*yaml.Node, error) {
	switch typed := value.(type) {
	case nil:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null"}, nil
	case string:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: typed}, nil
	case bool:
		return boolYAMLNode(typed), nil
	case json.Number:
		if _, errInt64 := typed.Int64(); errInt64 == nil {
			return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: typed.String()}, nil
		}
		if _, errFloat64 := typed.Float64(); errFloat64 == nil {
			return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!float", Value: typed.String()}, nil
		}
		return nil, fmt.Errorf("invalid number %q", typed.String())
	case float64:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!float", Value: strconv.FormatFloat(typed, 'f', -1, 64)}, nil
	case []any:
		node := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		for _, item := range typed {
			child, errChild := yamlNodeFromJSONValue(item)
			if errChild != nil {
				return nil, errChild
			}
			node.Content = append(node.Content, child)
		}
		return node, nil
	case map[string]any:
		return yamlNodeFromJSONObject(typed)
	default:
		return nil, fmt.Errorf("unsupported value type %T", value)
	}
}

func yamlNodeToJSONValue(node *yaml.Node) (any, error) {
	if node == nil {
		return nil, nil
	}
	switch node.Kind {
	case yaml.MappingNode:
		out := make(map[string]any, len(node.Content)/2)
		for index := 0; index+1 < len(node.Content); index += 2 {
			key := node.Content[index]
			value := node.Content[index+1]
			if key == nil {
				continue
			}
			child, errChild := yamlNodeToJSONValue(value)
			if errChild != nil {
				return nil, fmt.Errorf("%s: %w", key.Value, errChild)
			}
			out[key.Value] = child
		}
		return out, nil
	case yaml.SequenceNode:
		out := make([]any, 0, len(node.Content))
		for _, childNode := range node.Content {
			child, errChild := yamlNodeToJSONValue(childNode)
			if errChild != nil {
				return nil, errChild
			}
			out = append(out, child)
		}
		return out, nil
	case yaml.ScalarNode:
		if node.Tag == "!!str" || node.Tag == "" {
			return node.Value, nil
		}
		var value any
		if errDecode := node.Decode(&value); errDecode != nil {
			return nil, errDecode
		}
		return value, nil
	case yaml.AliasNode:
		return yamlNodeToJSONValue(node.Alias)
	default:
		return nil, fmt.Errorf("unsupported YAML node kind %d", node.Kind)
	}
}

func emptyYAMLMappingNode() *yaml.Node {
	return &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
}

func boolYAMLNode(value bool) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: strconv.FormatBool(value)}
}

func intYAMLNode(value int) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(value)}
}

func setYAMLMappingValue(mapping *yaml.Node, key string, value *yaml.Node) {
	if mapping.Kind != yaml.MappingNode {
		*mapping = *emptyYAMLMappingNode()
	}
	for index := 0; index+1 < len(mapping.Content); index += 2 {
		if mapping.Content[index] != nil && mapping.Content[index].Value == key {
			mapping.Content[index+1] = value
			return
		}
	}
	mapping.Content = append(mapping.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, value)
}

func deleteYAMLMappingKey(mapping *yaml.Node, key string) {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return
	}
	for index := 0; index+1 < len(mapping.Content); index += 2 {
		if mapping.Content[index] != nil && mapping.Content[index].Value == key {
			mapping.Content = append(mapping.Content[:index], mapping.Content[index+2:]...)
			return
		}
	}
}

func cloneYAMLNode(node *yaml.Node) *yaml.Node {
	if node == nil {
		return nil
	}
	out := *node
	if len(node.Content) > 0 {
		out.Content = make([]*yaml.Node, 0, len(node.Content))
		for _, child := range node.Content {
			out.Content = append(out.Content, cloneYAMLNode(child))
		}
	}
	return &out
}
