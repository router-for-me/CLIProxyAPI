package management

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/lifecycle"
)

const (
	// DefaultHandoffGraceMs is the default grace window for a replacement supervisor to claim the proxy.
	DefaultHandoffGraceMs = 60_000
	// MinHandoffGraceMs prevents zero-length handoff leases from racing normal restarts.
	MinHandoffGraceMs = 100
	// MaxHandoffGraceMs caps how long an unclaimed proxy may outlive its previous supervisor.
	MaxHandoffGraceMs = 300_000
	// handoffTokenBytes gives 256 bits of server-generated entropy (64 hex chars).
	handoffTokenBytes = 32
)

type handoffRequest struct {
	GraceMs *int64 `json:"grace_ms"`
}

type claimRequest struct {
	HandoffToken       string `json:"handoff_token"`
	SupervisorPassword string `json:"supervisor_password"`
	ParentPID          int    `json:"parent_pid"`
}

func (h *Handler) clearPendingHandoff() {
	h.getParentWatcher().ClearHandoff()
}

func newRandomHandoffToken() (string, error) {
	buf := make([]byte, handoffTokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// HandoffServer starts a bounded supervisor handoff lease: parent-pid exit monitoring
// is suspended until ClaimServer adopts the proxy or the lease expires (which shuts down gracefully).
// Only loopback callers authenticated with the active supervisor password may initiate handoff.
func (h *Handler) HandoffServer(c *gin.Context) {
	if !isLoopbackRequest(c) {
		c.JSON(http.StatusForbidden, gin.H{"error": "handoff is only allowed from localhost"})
		return
	}
	if !c.GetBool(managementSupervisorKey) {
		c.JSON(http.StatusForbidden, gin.H{"error": "handoff requires the supervisor password"})
		return
	}

	var req handoffRequest
	if errBind := c.ShouldBindJSON(&req); errBind != nil && !errors.Is(errBind, io.EOF) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid handoff payload"})
		return
	}

	graceMs := int64(DefaultHandoffGraceMs)
	if req.GraceMs != nil {
		if *req.GraceMs < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "grace_ms must be non-negative"})
			return
		}
		if *req.GraceMs > 0 {
			graceMs = *req.GraceMs
			if graceMs < MinHandoffGraceMs {
				graceMs = MinHandoffGraceMs
			} else if graceMs > MaxHandoffGraceMs {
				graceMs = MaxHandoffGraceMs
			}
		}
	}

	token, errToken := newRandomHandoffToken()
	if errToken != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate handoff token"})
		return
	}

	grace := time.Duration(graceMs) * time.Millisecond
	expiresAt, errHandoff := h.getParentWatcher().StartHandoff(grace, token)
	if errHandoff != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "server is shutting down"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status":        "handoff_pending",
		"handoff_token": token,
		"grace_ms":      graceMs,
		"expires_at":    expiresAt.UTC().Format(time.RFC3339Nano),
	})
}

// ClaimServer completes a supervisor handoff using the single-use handoff token,
// rotates the in-memory supervisor password, and re-arms parent-pid monitoring.
func (h *Handler) ClaimServer(c *gin.Context) {
	setManagementHeaders(c)

	if !isLoopbackRequest(c) {
		c.JSON(http.StatusForbidden, gin.H{"error": "claim is only allowed from localhost"})
		return
	}

	var req claimRequest
	if errBind := c.ShouldBindJSON(&req); errBind != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid claim payload"})
		return
	}
	if req.HandoffToken == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": lifecycle.ErrInvalidHandoff.Error()})
		return
	}
	if len(req.SupervisorPassword) < MinSupervisorPasswordLength || strings.TrimSpace(req.SupervisorPassword) != req.SupervisorPassword {
		c.JSON(http.StatusBadRequest, gin.H{"error": "supervisor_password must be at least 32 non-whitespace-bounded characters"})
		return
	}
	if req.ParentPID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "parent_pid must be a positive integer"})
		return
	}

	errClaim := h.getParentWatcher().ClaimHandoff(context.Background(), req.HandoffToken, req.ParentPID, func() {
		h.SetSupervisorPassword(req.SupervisorPassword)
	})
	if errClaim != nil {
		switch {
		case errors.Is(errClaim, lifecycle.ErrInvalidHandoff):
			c.JSON(http.StatusUnauthorized, gin.H{"error": lifecycle.ErrInvalidHandoff.Error()})
		case errors.Is(errClaim, lifecycle.ErrParentUnavailable):
			c.JSON(http.StatusConflict, gin.H{"error": "parent_pid is not watchable"})
		default:
			c.JSON(http.StatusInternalServerError, gin.H{"error": errClaim.Error()})
		}
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status":     "claimed",
		"parent_pid": req.ParentPID,
	})
}
