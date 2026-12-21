// Package managementv8 provides v8-only management API handlers isolated from
// the deprecated /v0/management handler package.
package managementv8

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
)

// Handler serves v8-only management operations.
type Handler struct {
	authManager *coreauth.Manager
}

// NewHandler creates a v8 management handler bound to authManager.
func NewHandler(authManager *coreauth.Manager) *Handler {
	return &Handler{authManager: authManager}
}

func (h *Handler) lookupAuth(name, authIndex string) (*coreauth.Auth, bool) {
	name = strings.TrimSpace(name)
	authIndex = strings.TrimSpace(authIndex)
	if h == nil || h.authManager == nil || (name == "" && authIndex == "") {
		return nil, false
	}
	if authIndex == "" {
		if auth, ok := h.authManager.GetByID(name); ok && auth != nil {
			return auth, true
		}
		for _, auth := range h.authManager.List() {
			if auth != nil && strings.TrimSpace(auth.FileName) == name {
				return auth, true
			}
		}
		return nil, false
	}
	for _, auth := range h.authManager.List() {
		if auth == nil {
			continue
		}
		if name != "" && strings.TrimSpace(auth.ID) != name && strings.TrimSpace(auth.FileName) != name {
			continue
		}
		if strings.TrimSpace(auth.EnsureIndex()) == authIndex {
			return auth, true
		}
	}
	return nil, false
}

// DeleteSessionAffinity releases session affinity bindings for either a single
// session (session_id) or every session bound to a single credential
// (auth_index and/or name). In-flight requests are unaffected.
func (h *Handler) DeleteSessionAffinity(c *gin.Context) {
	if h == nil || h.authManager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "core auth manager unavailable"})
		return
	}

	rawSessionID, hasSessionParam := c.GetQuery("session_id")
	rawAuthIndex, hasAuthIndexParam := c.GetQuery("auth_index")
	rawName, hasNameParam := c.GetQuery("name")
	hasCredentialParam := hasAuthIndexParam || hasNameParam

	if hasSessionParam && hasCredentialParam {
		c.JSON(http.StatusBadRequest, gin.H{"error": "specify either session_id or credential (auth_index/name), not both"})
		return
	}
	if !hasSessionParam && !hasCredentialParam {
		c.JSON(http.StatusBadRequest, gin.H{"error": "session_id, auth_index, or name is required"})
		return
	}

	if hasSessionParam {
		sessionID := cliproxysession.NormalizeExplicitID(rawSessionID)
		if sessionID == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid session_id"})
			return
		}
		result := h.authManager.InvalidateSessionAffinity(sessionID)
		c.JSON(http.StatusOK, gin.H{
			"status":        "ok",
			"session_id":    sessionID,
			"removed":       result.Removed,
			"cache_removed": result.CacheRemoved,
			"lcp_removed":   result.LCPRemoved,
			"active":        result.Active,
		})
		return
	}

	authIndex := strings.TrimSpace(rawAuthIndex)
	name := strings.TrimSpace(rawName)
	if authIndex == "" && name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "auth_index or name must not be empty"})
		return
	}

	targetAuth, okTarget := h.lookupAuth(name, authIndex)
	if !okTarget || targetAuth == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "auth not found"})
		return
	}
	resolvedIndex := strings.TrimSpace(targetAuth.EnsureIndex())
	result := h.authManager.InvalidateAuthSessionAffinity(targetAuth.ID)
	c.JSON(http.StatusOK, gin.H{
		"status":        "ok",
		"auth_index":    resolvedIndex,
		"removed":       result.Removed,
		"cache_removed": result.CacheRemoved,
		"lcp_removed":   result.LCPRemoved,
		"active":        result.Active,
	})
}
