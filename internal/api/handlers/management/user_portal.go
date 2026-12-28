package management

import (
	"bytes"
	_ "embed"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// The user portal lets an access user (config access.users) log in their own
// upstream accounts and manage them. Every credential created here is owned by
// the user, and only that user's API keys can route requests to it.

//go:embed user_portal.html
var userPortalHTML []byte

// userPortalProviders lists the built-in OAuth providers a user may log in from the portal.
var userPortalProviders = map[string]string{
	"claude":       "claude",
	"anthropic":    "claude",
	"codex":        "codex",
	"openai":       "codex",
	"antigravity":  "antigravity",
	"xai":          "xai",
	"devin":        "devin",
	"copilot":      "copilot",
	"kimi":         "kimi",
	"kimi-ai":      "kimi-ai",
	"meta":         "meta",
	"google-ultra": "google-ultra",
}

// portalUser returns the access user authenticated on the request.
func portalUser(c *gin.Context) (coreauth.CredentialOwnerScope, bool) {
	raw, exists := c.Get("accessMetadata")
	scope := coreauth.CredentialOwnerScopeFromAccessMetadata(raw, exists)
	scope.User = coreauth.NormalizeOwner(scope.User)
	return scope, scope.User != ""
}

// UserPortalMiddleware rejects requests whose API key does not belong to an access user.
func (h *Handler) UserPortalMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, ok := portalUser(c); !ok {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "this API key is not bound to a user; add it under access.users"})
			return
		}
		c.Next()
	}
}

// GetUserPortalPage serves the self-service login page.
func (h *Handler) GetUserPortalPage(c *gin.Context) {
	c.Data(http.StatusOK, "text/html; charset=utf-8", userPortalHTML)
}

// GetUserPortalMe reports the authenticated access user.
func (h *Handler) GetUserPortalMe(c *gin.Context) {
	scope, _ := portalUser(c)
	providers := make([]string, 0, len(userPortalProviders))
	seen := make(map[string]struct{})
	for _, provider := range userPortalProviders {
		if _, ok := seen[provider]; !ok {
			seen[provider] = struct{}{}
			providers = append(providers, provider)
		}
	}
	sort.Strings(providers)
	c.JSON(http.StatusOK, gin.H{"user": scope.User, "allow_shared": scope.AllowShared, "providers": providers})
}

// ListUserPortalCredentials lists the credentials owned by the authenticated user.
func (h *Handler) ListUserPortalCredentials(c *gin.Context) {
	scope, _ := portalUser(c)
	if h.authManager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "core auth manager unavailable"})
		return
	}
	files := make([]gin.H, 0)
	for _, auth := range h.authManager.List() {
		if auth == nil || !strings.EqualFold(coreauth.AuthOwner(auth), scope.User) {
			continue
		}
		email := ""
		if auth.Attributes != nil {
			email = auth.Attributes["email"]
		}
		files = append(files, gin.H{
			"name":     firstNonEmpty(strings.TrimSpace(auth.FileName), auth.ID),
			"provider": auth.Provider,
			"label":    auth.Label,
			"email":    email,
			"status":   auth.Status,
			"disabled": auth.Disabled,
		})
	}
	sort.Slice(files, func(i, j int) bool { return files[i]["name"].(string) < files[j]["name"].(string) })
	c.JSON(http.StatusOK, gin.H{"files": files})
}

// DeleteUserPortalCredential removes one credential owned by the authenticated user.
func (h *Handler) DeleteUserPortalCredential(c *gin.Context) {
	scope, _ := portalUser(c)
	name := strings.TrimSpace(c.Query("name"))
	if name == "" || isUnsafeAuthFileName(name) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid name"})
		return
	}
	target := h.findAuthForDelete(name)
	if target == nil || !strings.EqualFold(coreauth.AuthOwner(target), scope.User) {
		c.JSON(http.StatusNotFound, gin.H{"error": "credential not found"})
		return
	}
	if _, status, errDelete := h.deleteAuthFileByName(c.Request.Context(), name); errDelete != nil {
		c.JSON(status, gin.H{"error": errDelete.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

// StartUserPortalOAuth starts a built-in OAuth login whose credential is owned by the user.
// Targeted recovery, proxies and plugin providers are intentionally not exposed here.
func (h *Handler) StartUserPortalOAuth(c *gin.Context) {
	scope, _ := portalUser(c)
	var req struct {
		Provider string `json:"provider"`
	}
	if errBind := c.ShouldBindJSON(&req); errBind != nil {
		c.JSON(clienterror.HTTPStatusFromErrorOr(errBind, http.StatusBadRequest), gin.H{"error": "invalid body"})
		return
	}
	provider, ok := userPortalProviders[strings.ToLower(strings.TrimSpace(req.Provider))]
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported provider"})
		return
	}
	body, errMarshal := json.Marshal(map[string]any{"provider": provider, "is_webui": false})
	if errMarshal != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to build request"})
		return
	}
	c.Request.Method = http.MethodPost
	c.Request.URL.RawQuery = ""
	c.Request.Body = io.NopCloser(bytes.NewReader(body))
	c.Request.ContentLength = int64(len(body))
	c.Set(oauthSessionOwnerContextKey, scope.User)
	h.StartOAuthV8(c)
}

// GetUserPortalOAuthStatus polls a login session started by the same user.
func (h *Handler) GetUserPortalOAuthStatus(c *gin.Context) {
	if !h.requireOwnOAuthSession(c, c.Query("state")) {
		return
	}
	h.GetAuthStatus(c)
}

// PostUserPortalOAuthCallback accepts the pasted redirect URL for a login started by the same user.
func (h *Handler) PostUserPortalOAuthCallback(c *gin.Context) {
	var req oauthCallbackRequest
	if errBind := c.ShouldBindJSON(&req); errBind != nil {
		c.JSON(clienterror.HTTPStatusFromErrorOr(errBind, http.StatusBadRequest), gin.H{"status": "error", "error": "invalid body"})
		return
	}
	state := strings.TrimSpace(req.State)
	if state == "" {
		state = stateFromRedirectURL(req.RedirectURL)
	}
	if !h.requireOwnOAuthSession(c, state) {
		return
	}
	h.handleOAuthCallback(c, req)
}

// CancelUserPortalOAuth cancels a login session started by the same user.
func (h *Handler) CancelUserPortalOAuth(c *gin.Context) {
	if !h.requireOwnOAuthSession(c, c.Query("state")) {
		return
	}
	h.CancelAuthSession(c)
}

func (h *Handler) requireOwnOAuthSession(c *gin.Context, state string) bool {
	scope, _ := portalUser(c)
	state = strings.TrimSpace(state)
	if state == "" || ValidateOAuthState(state) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "invalid state"})
		return false
	}
	if owner := GetOAuthSessionOwner(state); owner == "" || !strings.EqualFold(owner, scope.User) {
		c.JSON(http.StatusNotFound, gin.H{"status": "error", "error": "unknown or expired state"})
		return false
	}
	return true
}

// stateFromRedirectURL mirrors handleOAuthCallback's state extraction.
func stateFromRedirectURL(raw string) string {
	u, errParse := url.Parse(strings.TrimSpace(raw))
	if errParse != nil {
		return ""
	}
	return strings.TrimSpace(u.Query().Get("state"))
}
