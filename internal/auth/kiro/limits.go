package kiro

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	log "github.com/sirupsen/logrus"
)

const (
	usageLimitsTarget = "AmazonCodeWhispererService.GetUsageLimits"
	usageLimitsUSURL  = "https://codewhisperer.us-east-1.amazonaws.com/"
	usageLimitsEUURL  = "https://q.eu-central-1.amazonaws.com/"
	creditResource    = "CREDIT"
)

// UsageLimits is the monthly credit allowance of one Kiro subscription.
type UsageLimits struct {
	// PlanUsed is the credit usage counted against the plan, overage excluded.
	PlanUsed  float64
	PlanLimit float64
	// OverageUsed is the usage billed beyond the plan; OverageCap is its ceiling.
	OverageUsed float64
	OverageCap  float64
	// ResetAt is when the monthly allowance resets; zero when unreported.
	ResetAt time.Time
}

// RemainingPercent is the unused share of the plan allowance, 0..100.
func (u UsageLimits) RemainingPercent() float64 {
	if u.PlanLimit <= 0 {
		return 0
	}
	return min(100, max(0, 100*(u.PlanLimit-u.PlanUsed)/u.PlanLimit))
}

type usageBreakdown struct {
	ResourceType                 string  `json:"resourceType"`
	CurrentUsageWithPrecision    float64 `json:"currentUsageWithPrecision"`
	UsageLimitWithPrecision      float64 `json:"usageLimitWithPrecision"`
	CurrentOveragesWithPrecision float64 `json:"currentOveragesWithPrecision"`
	OverageCapWithPrecision      float64 `json:"overageCapWithPrecision"`
	NextDateReset                float64 `json:"nextDateReset"`
}

type usageLimitsResponse struct {
	UsageBreakdownList []usageBreakdown `json:"usageBreakdownList"`
	NextDateReset      float64          `json:"nextDateReset"`
}

// usageLimitsURL picks the CodeWhisperer endpoint that serves the profile's region.
// A token without a profile (Builder ID) uses US East; a profile in any other
// region is rejected rather than sent to the wrong one.
func usageLimitsURL(t Token) (string, error) {
	if t.ProfileArn == "" {
		return usageLimitsUSURL, nil
	}
	parts := strings.Split(t.ProfileArn, ":")
	if len(parts) < 6 || parts[0] != "arn" || parts[2] != "codewhisperer" {
		return "", fmt.Errorf("kiro: malformed profile ARN %q", t.ProfileArn)
	}
	switch parts[3] {
	case "us-east-1":
		return usageLimitsUSURL, nil
	case "eu-central-1":
		return usageLimitsEUURL, nil
	default:
		return "", fmt.Errorf("kiro: usage limits are not available for profile region %q", parts[3])
	}
}

// GetUsageLimits reads the credit usage and monthly limit of the token's subscription.
func GetUsageLimits(ctx context.Context, client *http.Client, t Token) (UsageLimits, error) {
	endpoint, err := usageLimitsURL(t)
	if err != nil {
		return UsageLimits{}, err
	}
	body := []byte("{}")
	if t.ProfileArn != "" {
		if body, err = json.Marshal(map[string]string{"profileArn": t.ProfileArn}); err != nil {
			return UsageLimits{}, fmt.Errorf("kiro: encode usage limits request: %w", err)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return UsageLimits{}, fmt.Errorf("kiro: build usage limits request: %w", err)
	}
	t.ApplyRequestHeaders(req.Header)
	req.Header.Set("Content-Type", "application/x-amz-json-1.0")
	req.Header.Set("X-Amz-Target", usageLimitsTarget)
	resp, err := client.Do(req)
	if err != nil {
		return UsageLimits{}, fmt.Errorf("kiro: usage limits request: %w", err)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("kiro: close usage limits response body: %v", errClose)
		}
	}()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return UsageLimits{}, fmt.Errorf("kiro: read usage limits response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return UsageLimits{}, fmt.Errorf("kiro: usage limits failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	var parsed usageLimitsResponse
	if err = json.Unmarshal(respBody, &parsed); err != nil {
		return UsageLimits{}, fmt.Errorf("kiro: parse usage limits response: %w", err)
	}
	return creditLimits(parsed)
}

func creditLimits(parsed usageLimitsResponse) (UsageLimits, error) {
	for _, b := range parsed.UsageBreakdownList {
		if !strings.EqualFold(b.ResourceType, creditResource) {
			continue
		}
		if b.UsageLimitWithPrecision <= 0 {
			return UsageLimits{}, fmt.Errorf("kiro: usage limits report no plan allowance")
		}
		if b.CurrentUsageWithPrecision < 0 || b.CurrentOveragesWithPrecision < 0 || b.OverageCapWithPrecision < 0 {
			return UsageLimits{}, fmt.Errorf("kiro: usage limits report negative credit values")
		}
		reset := b.NextDateReset
		if reset <= 0 {
			reset = parsed.NextDateReset
		}
		out := UsageLimits{
			PlanUsed:    max(0, b.CurrentUsageWithPrecision-b.CurrentOveragesWithPrecision),
			PlanLimit:   b.UsageLimitWithPrecision,
			OverageUsed: b.CurrentOveragesWithPrecision,
			OverageCap:  b.OverageCapWithPrecision,
		}
		if reset > 0 {
			out.ResetAt = time.Unix(int64(reset), 0).UTC()
		}
		return out, nil
	}
	return UsageLimits{}, fmt.Errorf("kiro: usage limits response has no %s breakdown", creditResource)
}
