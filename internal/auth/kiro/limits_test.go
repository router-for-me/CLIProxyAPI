package kiro

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
)

const usageLimitsBody = `{
  "nextDateReset": 1767225600,
  "usageBreakdownList": [
    {"resourceType": "AGENTIC_REQUEST", "currentUsageWithPrecision": 3, "usageLimitWithPrecision": 50},
    {
      "resourceType": "CREDIT",
      "currentUsageWithPrecision": 1100.5,
      "usageLimitWithPrecision": 1000,
      "currentOveragesWithPrecision": 150.5,
      "overageCapWithPrecision": 500,
      "nextDateReset": 1767225600,
      "bonuses": [{"bonusCode": "WELCOME", "currentUsage": 0, "usageLimit": 100}]
    }
  ]
}`

func TestGetUsageLimitsSplitsPlanAndOverage(t *testing.T) {
	var gotBody []byte
	var gotHeader http.Header
	client, rt := newRedirectClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		gotHeader = r.Header.Clone()
		_, _ = w.Write([]byte(usageLimitsBody))
	})
	tok := Token{AccessToken: "access", AuthMethod: AuthMethodSocial, ProfileArn: "arn:aws:codewhisperer:us-east-1:123:profile/ABC"}
	limits, err := GetUsageLimits(context.Background(), client, tok)
	if err != nil {
		t.Fatal(err)
	}
	if rt.seen[0] != "https://codewhisperer.us-east-1.amazonaws.com/" {
		t.Fatalf("URL = %s", rt.seen[0])
	}
	if got := gotHeader.Get("X-Amz-Target"); got != "AmazonCodeWhispererService.GetUsageLimits" {
		t.Fatalf("X-Amz-Target = %q", got)
	}
	if got := gotHeader.Get("Content-Type"); got != "application/x-amz-json-1.0" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := gotHeader.Get("Authorization"); got != "Bearer access" {
		t.Fatalf("Authorization = %q", got)
	}
	if got := ojson.GetBytes(gotBody, "profileArn").String(); got != tok.ProfileArn {
		t.Fatalf("profileArn = %q", got)
	}
	want := UsageLimits{PlanUsed: 950, PlanLimit: 1000, OverageUsed: 150.5, OverageCap: 500, ResetAt: time.Unix(1767225600, 0).UTC()}
	if limits != want {
		t.Fatalf("limits = %+v, want %+v", limits, want)
	}
	if got := limits.RemainingPercent(); got != 5 {
		t.Fatalf("RemainingPercent = %v, want 5", got)
	}
}

func TestGetUsageLimitsRegionRouting(t *testing.T) {
	cases := []struct {
		name, arn, wantURL, wantBody string
	}{
		{"frankfurt profile", "arn:aws:codewhisperer:eu-central-1:1:profile/X", "https://q.eu-central-1.amazonaws.com/", `{"profileArn":"arn:aws:codewhisperer:eu-central-1:1:profile/X"}`},
		{"no profile", "", "https://codewhisperer.us-east-1.amazonaws.com/", `{}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody string
			client, rt := newRedirectClient(t, func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				gotBody = string(raw)
				_, _ = w.Write([]byte(usageLimitsBody))
			})
			if _, err := GetUsageLimits(context.Background(), client, Token{AccessToken: "a", ProfileArn: tc.arn}); err != nil {
				t.Fatal(err)
			}
			if rt.seen[0] != tc.wantURL {
				t.Fatalf("URL = %s, want %s", rt.seen[0], tc.wantURL)
			}
			if gotBody != tc.wantBody {
				t.Fatalf("body = %s, want %s", gotBody, tc.wantBody)
			}
		})
	}
}

func TestGetUsageLimitsRejectsUnsupportedProfileRegion(t *testing.T) {
	client, rt := newRedirectClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(usageLimitsBody))
	})
	_, err := GetUsageLimits(context.Background(), client, Token{AccessToken: "a", ProfileArn: "arn:aws:codewhisperer:ap-south-1:1:profile/X"})
	if err == nil || !strings.Contains(err.Error(), "ap-south-1") {
		t.Fatalf("err = %v, want unsupported region", err)
	}
	if len(rt.seen) != 0 {
		t.Fatalf("sent request to %v for an unsupported region", rt.seen)
	}
}

func TestGetUsageLimitsErrors(t *testing.T) {
	cases := []struct {
		name, body, want string
		status           int
	}{
		{"upstream rejection", `{"message":"expired"}`, "(403)", http.StatusForbidden},
		{"no credit breakdown", `{"usageBreakdownList":[{"resourceType":"AGENTIC_REQUEST","usageLimitWithPrecision":50}]}`, "no CREDIT", http.StatusOK},
		{"zero allowance", `{"usageBreakdownList":[{"resourceType":"CREDIT","usageLimitWithPrecision":0}]}`, "no plan allowance", http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, _ := newRedirectClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			_, err := GetUsageLimits(context.Background(), client, Token{AccessToken: "a"})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestValidRegionRejectsHostInjection(t *testing.T) {
	for _, ok := range []string{"us-east-1", "eu-central-1", "us-gov-west-1"} {
		if !ValidRegion(ok) {
			t.Errorf("ValidRegion(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"", "us-east", "evil.com/x", "us-east-1.attacker.net#", "US-EAST-1", "us--1", "us-east-1a"} {
		if ValidRegion(bad) {
			t.Errorf("ValidRegion(%q) = true, want false", bad)
		}
	}
	tok := Token{ProfileArn: "arn:aws:codewhisperer:attacker.net#:123:profile/x"}
	if got := tok.RuntimeRegion(); got != DefaultRegion {
		t.Errorf("RuntimeRegion() = %q, want default for a crafted ARN", got)
	}
}
