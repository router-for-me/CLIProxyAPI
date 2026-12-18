package management

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/agentconfig"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

const agentConfigProvider = "cliproxyapi"

const agentConfigRequestBodyLimit = 8 << 10

type agentConfigRequest struct {
	APIKey   string   `json:"api_key"`
	Label    string   `json:"label"`
	BaseURL  string   `json:"base_url"`
	Models   []string `json:"models"`
	Password string   `json:"password"`
}

type agentConfigResponse struct {
	Status       string          `json:"status,omitempty"`
	OK           bool            `json:"ok"`
	Provider     string          `json:"provider"`
	Found        bool            `json:"found"`
	APIKey       string          `json:"api_key,omitempty"`
	APIKeyMasked string          `json:"api_key_masked,omitempty"`
	Label        string          `json:"label"`
	Endpoint     string          `json:"endpoint"`
	Models       []string        `json:"models"`
	URL          string          `json:"url"`
	Link         string          `json:"link"`
	Bundle       json.RawMessage `json:"bundle,omitempty"`
	BundleBase64 string          `json:"bundle_base64,omitempty"`
}

// GetAgentConfigLink returns a shared AgentConfig deep link and .acfg bundle
// for a configured client API key.
func (h *Handler) GetAgentConfigLink(c *gin.Context) {
	body, err := c.GetRawData()
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "failed to read body"})
		return
	}
	if len(body) > agentConfigRequestBodyLimit {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"ok": false, "error": "agentconfig_bundle_too_large"})
		return
	}
	var req agentConfigRequest
	if trimmed := strings.TrimSpace(string(body)); trimmed != "" {
		if err := json.Unmarshal(body, &req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "invalid body"})
			return
		}
	}
	req.APIKey = strings.TrimSpace(req.APIKey)
	if req.APIKey == "" {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "api_key is required"})
		return
	}

	apiKeys, configuredBaseURL := h.agentConfigSnapshot()
	found := false
	for _, key := range apiKeys {
		if strings.TrimSpace(key) == req.APIKey {
			found = true
			break
		}
	}
	if !found {
		c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": "api_key not found"})
		return
	}

	baseURL := strings.TrimSpace(req.BaseURL)
	if baseURL == "" {
		baseURL = strings.TrimSpace(configuredBaseURL)
	}
	if baseURL == "" {
		baseURL = agentConfigBaseURLFromRequest(c)
	}
	models := req.Models
	if len(models) == 0 {
		models = availableAgentConfigModels()
	}
	if req.Label == "" {
		req.Label = "CLIProxyAPI"
	}
	options := agentconfig.Options{
		Provider: agentConfigProvider,
		Source:   agentConfigProvider,
		Label:    req.Label,
		BaseURL:  baseURL,
		Models:   models,
		Password: req.Password,
	}
	if req.Password != "" {
		options.APIKey = req.APIKey
	}
	result, err := agentconfig.Build(options)
	if err != nil {
		switch err {
		case agentconfig.ErrMissingBaseURL:
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "invalid_agentconfig_request", "error_message": "Gateway address is missing"})
		case agentconfig.ErrMissingPassword:
			c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": "agentconfig_password_required", "error_message": "A password is required to export credentials"})
		case agentconfig.ErrTooLarge:
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"ok": false, "error": "agentconfig_bundle_too_large", "error_message": "Bundle is too large for an agentconfig deep link"})
		default:
			c.JSON(http.StatusInternalServerError, gin.H{"ok": false, "error": "agentconfig_build_failed"})
		}
		return
	}
	modelsOut := result.Models
	if modelsOut == nil {
		modelsOut = []string{}
	}
	maskedKey := maskAPIKeyForAgentConfig(req.APIKey)
	c.JSON(http.StatusOK, agentConfigResponse{
		Status:       "ok",
		OK:           true,
		Provider:     agentConfigProvider,
		Found:        true,
		APIKey:       maskedKey,
		APIKeyMasked: maskedKey,
		Label:        result.Label,
		Endpoint:     result.Endpoint,
		Models:       modelsOut,
		URL:          result.Link,
		Link:         result.Link,
		Bundle:       json.RawMessage(result.Bundle),
		BundleBase64: base64.RawURLEncoding.EncodeToString(result.Bundle),
	})
}

func (h *Handler) agentConfigSnapshot() ([]string, string) {
	if h == nil {
		return nil, ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cfg == nil {
		return nil, ""
	}
	keys := append([]string(nil), h.cfg.APIKeys...)
	return keys, h.cfg.RemoteManagement.BaseURL
}

func availableAgentConfigModels() []string {
	infos := registry.GetGlobalRegistry().GetAvailableModelInfos()
	ids := make([]string, 0, len(infos))
	for _, info := range infos {
		if info == nil {
			continue
		}
		ids = append(ids, info.ID)
	}
	return ids
}

func agentConfigBaseURLFromRequest(c *gin.Context) string {
	if c == nil || c.Request == nil {
		return ""
	}
	scheme := ""
	if forwarded := strings.TrimSpace(strings.Split(c.GetHeader("X-Forwarded-Proto"), ",")[0]); forwarded == "http" || forwarded == "https" {
		scheme = forwarded
	}
	if scheme == "" {
		if c.Request.TLS != nil {
			scheme = "https"
		} else {
			scheme = "http"
		}
	}
	host := strings.TrimSpace(strings.Split(c.GetHeader("X-Forwarded-Host"), ",")[0])
	if host == "" {
		host = strings.TrimSpace(c.Request.Host)
	}
	if host == "" || strings.ContainsAny(host, " \t\r\n/?#@\\") {
		return ""
	}
	parsed, err := url.Parse("http://" + host)
	if err != nil || parsed.Host != host || parsed.Hostname() == "" || parsed.User != nil {
		return ""
	}
	return scheme + "://" + host
}

func maskAPIKeyForAgentConfig(key string) string {
	key = strings.TrimSpace(key)
	if len(key) <= 8 {
		return "****"
	}
	return key[:4] + "****" + key[len(key)-4:]
}
