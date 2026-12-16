package devin

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// CreateAuthRecord builds the shared CLI and management OAuth credential record.
// Profile and quota enrichment are best-effort; the session token is permanent.
func (s *DevinAuthService) CreateAuthRecord(ctx context.Context, token string) (*coreauth.Auth, error) {
	sessionToken := FormatSessionToken(token)
	if sessionToken == "" {
		return nil, fmt.Errorf("devin session token is required")
	}
	userName, userID, orgID, errSelf := s.FetchSelfProfile(ctx, sessionToken)
	if errSelf != nil {
		log.Warn("failed to fetch devin user profile")
	}
	userStatus, errStatus := s.FetchUserStatus(ctx, sessionToken, "")
	if errStatus != nil {
		log.Warn("failed to fetch devin user status and quota")
	}
	if errCtx := ctx.Err(); errCtx != nil {
		return nil, errCtx
	}

	var email, plan string
	userID = strings.TrimSpace(userID)
	orgID = strings.TrimSpace(orgID)
	if userStatus != nil {
		userName = cmp.Or(userName, userStatus.UserName)
		userID = cmp.Or(userID, strings.TrimSpace(userStatus.UserID))
		orgID = cmp.Or(orgID, strings.TrimSpace(userStatus.OrgID))
		email = userStatus.Email
		plan = userStatus.Plan
	}

	// One user can have separate subscriptions in different organizations.
	// Length-prefix the user ID and hash the pair for filesystem-safe names.
	kind, identity := "uid", fmt.Sprintf("%d:%s%s", len(userID), userID, orgID)
	if userID == "" {
		kind, identity = "session", sessionToken
	}
	digest := sha256.Sum256([]byte(identity))
	fileName := fmt.Sprintf("devin-%s-%x.json", kind, digest[:16])
	displayName := cmp.Or(userName, userID)
	if displayName == "" {
		displayName = fmt.Sprintf("user-%x", digest[:8])
	}
	label := fmt.Sprintf("Devin (%s)", displayName)
	if email != "" {
		label = fmt.Sprintf("Devin (%s - %s)", displayName, email)
	}

	attributes := map[string]string{
		"api_key":       sessionToken,
		"session_token": sessionToken,
		"user_name":     userName,
		"user_id":       userID,
		"org_id":        orgID,
		"base_url":      DefaultServerURL,
		"auth_kind":     "oauth",
	}
	metadata := map[string]any{
		"type":          "devin",
		"api_key":       sessionToken,
		"session_token": sessionToken,
		"user_name":     userName,
		"user_id":       userID,
		"org_id":        orgID,
		"auth_kind":     "oauth",
	}
	if email != "" {
		attributes["email"] = email
		metadata["email"] = email
	}
	if plan != "" {
		attributes["plan"] = plan
		metadata["plan"] = plan
	}

	quotaSignals := make(map[string]string)
	if plan != "" {
		quotaSignals["plan"] = plan
	}
	if userStatus != nil {
		quotaSignals["daily_quota_remaining_percent"] = fmt.Sprintf("%d%%", userStatus.DailyQuotaRemainingPercent)
		quotaSignals["weekly_quota_remaining_percent"] = fmt.Sprintf("%d%%", userStatus.WeeklyQuotaRemainingPercent)
		if !userStatus.DailyQuotaResetAt.IsZero() {
			quotaSignals["daily_quota_reset_at"] = userStatus.DailyQuotaResetAt.Format(time.RFC3339)
		}
		if !userStatus.WeeklyQuotaResetAt.IsZero() {
			quotaSignals["weekly_quota_reset_at"] = userStatus.WeeklyQuotaResetAt.Format(time.RFC3339)
		}
		if !userStatus.PlanStart.IsZero() {
			quotaSignals["plan_start"] = userStatus.PlanStart.Format(time.RFC3339)
		}
		if !userStatus.PlanEnd.IsZero() {
			quotaSignals["plan_end"] = userStatus.PlanEnd.Format(time.RFC3339)
		}
	}

	return &coreauth.Auth{
		ID:         fileName,
		Provider:   "devin",
		FileName:   fileName,
		Label:      label,
		Status:     coreauth.StatusActive,
		Attributes: attributes,
		Metadata:   metadata,
		Quota:      coreauth.QuotaState{ObservedAt: time.Now(), Signals: quotaSignals},
	}, nil
}
