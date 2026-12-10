package management

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	kiroauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/kiro"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// kiroRefreshTimeout bounds the token refresh only; repo policy allows timeouts
// during credential acquisition, not on the upstream call that follows.
const kiroRefreshTimeout = 30 * time.Second

// Seams for tests: the refresh path and the HTTP client of the usage-limits call.
var (
	newKiroLimitsPreparer = func(cfg *config.Config) coreauth.RequestAuthPreparer {
		return executor.NewKiroExecutor(cfg)
	}
	newKiroLimitsClient = func(h *Handler, auth *coreauth.Auth) *http.Client {
		return &http.Client{Transport: h.apiCallTransport(auth, "")}
	}
)

// GetKiroLimits returns the monthly credit limit of one Kiro credential,
// refreshing (and persisting) its access token first when it has expired.
func (h *Handler) GetKiroLimits(c *gin.Context) {
	name := strings.TrimSpace(c.Query("name"))
	if name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name is required"})
		return
	}
	auth, ok := h.lookupAuthFile(name, "")
	if !ok || auth == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "auth file not found"})
		return
	}
	if !strings.EqualFold(strings.TrimSpace(auth.Provider), "kiro") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "credential is not a kiro credential"})
		return
	}

	refreshCtx, cancel := context.WithTimeout(c.Request.Context(), kiroRefreshTimeout)
	prepared, err := h.authManager.PrepareRequestAuth(refreshCtx, newKiroLimitsPreparer(h.cfg), auth)
	cancel()
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "refresh kiro token: " + err.Error()})
		return
	}
	tok, err := kiroauth.TokenFromMetadata(prepared.Metadata)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	limits, err := kiroauth.GetUsageLimits(c.Request.Context(), newKiroLimitsClient(h, prepared), tok)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	var resetAt any
	if !limits.ResetAt.IsZero() {
		resetAt = limits.ResetAt.UTC().Format(time.RFC3339)
	}
	c.JSON(http.StatusOK, gin.H{
		"plan_used":         limits.PlanUsed,
		"plan_limit":        limits.PlanLimit,
		"remaining_percent": limits.RemainingPercent(),
		"reset_at":          resetAt,
		"overage_used":      limits.OverageUsed,
		"overage_cap":       limits.OverageCap,
	})
}
