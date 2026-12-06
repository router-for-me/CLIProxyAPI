package api

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// handleCodexUsage serves the rate-limit status Codex CLI polls for /status:
// GET /backend-api/wham/usage when chatgpt_base_url contains /backend-api,
// GET /api/codex/usage otherwise. Like /api/oauth/usage it never calls
// upstream; it reports the latest quota snapshot recorded from Codex response
// headers and websocket rate-limit events of the Codex credential
// soonest-reset routing would bind a new session to (see usageReportAuth).
func (s *Server) handleCodexUsage(c *gin.Context) {
	var auths []*coreauth.Auth
	if s.handlers != nil && s.handlers.AuthManager != nil {
		auths = s.handlers.AuthManager.List()
	}
	c.JSON(http.StatusOK, codexUsagePayload(auths, time.Now()))
}

// codexUsagePayload builds a RateLimitStatusPayload as returned by the ChatGPT
// backend. Codex decodes window fields as integers and requires plan_type;
// unknown plan names decode as "unknown".
func codexUsagePayload(auths []*coreauth.Auth, now time.Time) gin.H {
	payload := gin.H{"plan_type": "unknown", "rate_limit": nil, "credits": nil}
	auth := usageReportAuth(auths, "codex", now)
	if auth == nil {
		return payload
	}
	signals := auth.Quota.Signals
	planType := strings.TrimSpace(signals["X-Codex-Plan-Type"])
	if planType == "" {
		planType = strings.TrimSpace(auth.Attributes["plan_type"])
	}
	if planType != "" {
		payload["plan_type"] = strings.ToLower(planType)
	}

	rateLimit := gin.H{}
	limitReached, elapsed := false, false
	for _, window := range usageReportWindows(auth) {
		seconds := int64(window.Duration / time.Second)
		var snapshot gin.H
		switch {
		case !window.ResetAt.IsZero() && !window.ResetAt.After(now):
			// The window rolled over after the snapshot; report it idle, the
			// way upstream reports a window that has not started yet.
			elapsed = true
			if seconds <= 0 {
				continue
			}
			snapshot = gin.H{
				"used_percent":         0,
				"limit_window_seconds": seconds,
				"reset_after_seconds":  seconds,
				"reset_at":             now.Add(window.Duration).Unix(),
			}
		case window.UsedPercent != nil && !window.ResetAt.IsZero():
			used := int64(math.Round(*window.UsedPercent))
			limitReached = limitReached || used >= 100
			snapshot = gin.H{
				"used_percent":         used,
				"limit_window_seconds": seconds,
				"reset_after_seconds":  int64(math.Ceil(window.ResetAt.Sub(now).Seconds())),
				"reset_at":             window.ResetAt.Unix(),
			}
		default:
			continue
		}
		rateLimit[window.Name+"_window"] = snapshot
	}
	// An upstream limit-reached flag is only trusted while every window of
	// the snapshot is still current.
	if reached, err := strconv.ParseBool(strings.TrimSpace(signals["X-Codex-Limit-Reached"])); err == nil && reached && !elapsed {
		limitReached = true
	}
	rateLimit["limit_reached"] = limitReached
	rateLimit["allowed"] = !limitReached
	payload["rate_limit"] = rateLimit

	hasCredits, errHas := strconv.ParseBool(strings.TrimSpace(signals["X-Codex-Credits-Has-Credits"]))
	unlimited, errUnlimited := strconv.ParseBool(strings.TrimSpace(signals["X-Codex-Credits-Unlimited"]))
	if errHas == nil && errUnlimited == nil {
		credits := gin.H{"has_credits": hasCredits, "unlimited": unlimited}
		if balance := strings.TrimSpace(signals["X-Codex-Credits-Balance"]); balance != "" {
			credits["balance"] = balance
		}
		payload["credits"] = credits
	}
	return payload
}
