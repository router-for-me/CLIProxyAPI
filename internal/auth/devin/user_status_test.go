package devin

import (
	"context"
	"crypto/tls"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestBuildGetUserStatusRequest(t *testing.T) {
	reqBytes := BuildGetUserStatusRequest("test-token-123", "test-device-seed")
	if len(reqBytes) == 0 {
		t.Fatal("expected non-empty request bytes")
	}

	num, wireType, n := protowire.ConsumeTag(reqBytes)
	if num != 1 || wireType != protowire.BytesType {
		t.Fatalf("expected Field 1 BytesType, got num=%d wireType=%d", num, wireType)
	}

	f1Bytes, _ := protowire.ConsumeBytes(reqBytes[n:])
	if len(f1Bytes) == 0 {
		t.Fatal("expected non-empty ClientMetadata bytes")
	}
}

func buildMockUserStatusResponse() []byte {
	// PlanInfo
	var planInfo []byte
	planInfo = protowire.AppendTag(planInfo, 2, protowire.BytesType)
	planInfo = protowire.AppendString(planInfo, "Pro")

	var orgInfo []byte
	orgInfo = protowire.AppendTag(orgInfo, 4, protowire.BytesType)
	orgInfo = protowire.AppendString(orgInfo, "org-test-123")
	orgInfo = protowire.AppendTag(orgInfo, 8, protowire.BytesType)
	orgInfo = protowire.AppendString(orgInfo, "TestOrg")

	planInfo = protowire.AppendTag(planInfo, 33, protowire.BytesType)
	planInfo = protowire.AppendBytes(planInfo, orgInfo)

	// PlanStatus
	var planStatus []byte
	planStatus = protowire.AppendTag(planStatus, 1, protowire.BytesType)
	planStatus = protowire.AppendBytes(planStatus, planInfo)

	// plan_start
	var planStart []byte
	planStart = protowire.AppendTag(planStart, 1, protowire.VarintType)
	planStart = protowire.AppendVarint(planStart, 1789087364)
	planStatus = protowire.AppendTag(planStatus, 2, protowire.BytesType)
	planStatus = protowire.AppendBytes(planStatus, planStart)

	// plan_end
	var planEnd []byte
	planEnd = protowire.AppendTag(planEnd, 1, protowire.VarintType)
	planEnd = protowire.AppendVarint(planEnd, 1791679364)
	planStatus = protowire.AppendTag(planStatus, 3, protowire.BytesType)
	planStatus = protowire.AppendBytes(planStatus, planEnd)

	// daily quota: 100%
	planStatus = protowire.AppendTag(planStatus, 14, protowire.VarintType)
	planStatus = protowire.AppendVarint(planStatus, 100)

	// weekly quota: 50%
	planStatus = protowire.AppendTag(planStatus, 15, protowire.VarintType)
	planStatus = protowire.AppendVarint(planStatus, 50)

	// daily reset: 1789200000
	planStatus = protowire.AppendTag(planStatus, 17, protowire.VarintType)
	planStatus = protowire.AppendVarint(planStatus, 1789200000)

	// weekly reset: 1789286400
	planStatus = protowire.AppendTag(planStatus, 18, protowire.VarintType)
	planStatus = protowire.AppendVarint(planStatus, 1789286400)

	// UserStatus
	var userStatus []byte
	userStatus = protowire.AppendTag(userStatus, 3, protowire.BytesType)
	userStatus = protowire.AppendString(userStatus, "testuser")

	userStatus = protowire.AppendTag(userStatus, 5, protowire.BytesType)
	userStatus = protowire.AppendString(userStatus, "team-123")

	userStatus = protowire.AppendTag(userStatus, 7, protowire.BytesType)
	userStatus = protowire.AppendString(userStatus, "testuser@example.com")

	userStatus = protowire.AppendTag(userStatus, 13, protowire.BytesType)
	userStatus = protowire.AppendBytes(userStatus, planStatus)

	userStatus = protowire.AppendTag(userStatus, 36, protowire.BytesType)
	userStatus = protowire.AppendString(userStatus, "user-id-456")

	// Top-level response: Field 1 is UserStatus
	var resp []byte
	resp = protowire.AppendTag(resp, 1, protowire.BytesType)
	resp = protowire.AppendBytes(resp, userStatus)

	return resp
}

func TestParseGetUserStatusResponse(t *testing.T) {
	mockBytes := buildMockUserStatusResponse()

	status, err := ParseGetUserStatusResponse(mockBytes)
	if err != nil {
		t.Fatalf("ParseGetUserStatusResponse failed: %v", err)
	}

	if status.UserName != "testuser" {
		t.Errorf("expected UserName=testuser, got %q", status.UserName)
	}
	if status.Email != "testuser@example.com" {
		t.Errorf("expected Email=testuser@example.com, got %q", status.Email)
	}
	if status.UserID != "user-id-456" {
		t.Errorf("expected UserID=user-id-456, got %q", status.UserID)
	}
	if status.TeamID != "team-123" {
		t.Errorf("expected TeamID=team-123, got %q", status.TeamID)
	}
	if status.Plan != "Pro" {
		t.Errorf("expected Plan=Pro, got %q", status.Plan)
	}
	if status.OrgID != "org-test-123" {
		t.Errorf("expected OrgID=org-test-123, got %q", status.OrgID)
	}
	if status.OrgName != "TestOrg" {
		t.Errorf("expected OrgName=TestOrg, got %q", status.OrgName)
	}
	if status.DailyQuotaRemainingPercent != 100 {
		t.Errorf("expected DailyQuotaRemainingPercent=100, got %d", status.DailyQuotaRemainingPercent)
	}
	if status.WeeklyQuotaRemainingPercent != 50 {
		t.Errorf("expected WeeklyQuotaRemainingPercent=50, got %d", status.WeeklyQuotaRemainingPercent)
	}
	expectedDailyReset := time.Unix(1789200000, 0).UTC()
	if !status.DailyQuotaResetAt.Equal(expectedDailyReset) {
		t.Errorf("expected DailyQuotaResetAt=%v, got %v", expectedDailyReset, status.DailyQuotaResetAt)
	}
	expectedWeeklyReset := time.Unix(1789286400, 0).UTC()
	if !status.WeeklyQuotaResetAt.Equal(expectedWeeklyReset) {
		t.Errorf("expected WeeklyQuotaResetAt=%v, got %v", expectedWeeklyReset, status.WeeklyQuotaResetAt)
	}
}

func TestFetchUserStatusLiveMock(t *testing.T) {
	mockResp := buildMockUserStatusResponse()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != DevinGetUserStatusPath {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Connect-Protocol-Version") != "1" {
			t.Errorf("missing Connect-Protocol-Version header")
		}
		if r.Header.Get("Content-Type") != "application/proto" {
			t.Errorf("expected Content-Type application/proto, got %s", r.Header.Get("Content-Type"))
		}
		authHeader := r.Header.Get("Authorization")
		if authHeader != "Basic mytoken-mytoken" {
			t.Errorf("unexpected Authorization header: %s", authHeader)
		}

		w.Header().Set("Content-Type", "application/proto")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(mockResp)
	}))
	defer server.Close()

	svc := NewDevinAuthService(server.Client())
	svc.SetServerBaseURL(server.URL)

	status, err := svc.FetchUserStatus(context.Background(), "mytoken", "device-seed")
	if err != nil {
		t.Fatalf("FetchUserStatus failed: %v", err)
	}

	if status.Plan != "Pro" {
		t.Errorf("expected plan Pro, got %s", status.Plan)
	}
	if status.DailyQuotaRemainingPercent != 100 {
		t.Errorf("expected daily quota 100, got %d", status.DailyQuotaRemainingPercent)
	}
}

func TestLiveDevinUserStatus(t *testing.T) {
	if os.Getenv("CPA_LIVE_TEST") != "true" {
		t.Skip("skipping live test; set CPA_LIVE_TEST=true to run")
	}
	authPath := "../../../auths/devin-cli.json"
	data, err := os.ReadFile(authPath)
	if err != nil {
		t.Skip("auths/devin-cli.json not found, skipping live probe")
	}

	var authJSON struct {
		APIKey string `json:"api_key"`
	}
	if err := json.Unmarshal(data, &authJSON); err != nil || authJSON.APIKey == "" {
		t.Skip("invalid auths/devin-cli.json, skipping")
	}

	// Route through local mitmproxy / direct
	proxyURL, _ := url.Parse("http://127.0.0.1:28082")
	transport := &http.Transport{
		Proxy: http.ProxyURL(proxyURL),
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true,
		},
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   15 * time.Second,
	}

	svc := NewDevinAuthService(client)
	status, err := svc.FetchUserStatus(context.Background(), authJSON.APIKey, "")
	if err != nil {
		t.Skipf("Live FetchUserStatus skipped (network or proxy unreachable): %v", err)
	}

	t.Logf("Live Devin User Status:")
	t.Logf("  Email: %s", status.Email)
	t.Logf("  UserName: %s", status.UserName)
	t.Logf("  UserID: %s", status.UserID)
	t.Logf("  TeamID: %s", status.TeamID)
	t.Logf("  OrgID: %s", status.OrgID)
	t.Logf("  OrgName: %s", status.OrgName)
	t.Logf("  Plan: %s", status.Plan)
	t.Logf("  Daily Quota: %d%% (Resets at %v)", status.DailyQuotaRemainingPercent, status.DailyQuotaResetAt)
	t.Logf("  Weekly Quota: %d%% (Resets at %v)", status.WeeklyQuotaRemainingPercent, status.WeeklyQuotaResetAt)
	t.Logf("  Plan Period: %v -> %v", status.PlanStart, status.PlanEnd)

	if status.Plan != "Pro" {
		t.Errorf("expected plan Pro, got %s", status.Plan)
	}
	if status.Email == "" {
		t.Error("expected non-empty email")
	}
}

func TestParseGetUserStatusResponse_EnterpriseACU(t *testing.T) {
	// Nested plan_status.plan_info carries devin_info org details while top-level
	// GetUserStatusResponse.plan_info carries the authoritative plan_name.
	var nestedOrg []byte
	nestedOrg = protowire.AppendTag(nestedOrg, 4, protowire.BytesType)
	nestedOrg = protowire.AppendString(nestedOrg, "org-acme-1")
	nestedOrg = protowire.AppendTag(nestedOrg, 8, protowire.BytesType)
	nestedOrg = protowire.AppendString(nestedOrg, "Acme Labs")

	var nestedPlanInfo []byte
	nestedPlanInfo = protowire.AppendTag(nestedPlanInfo, 2, protowire.BytesType)
	nestedPlanInfo = protowire.AppendString(nestedPlanInfo, "Legacy Name")
	nestedPlanInfo = protowire.AppendTag(nestedPlanInfo, 33, protowire.BytesType)
	nestedPlanInfo = protowire.AppendBytes(nestedPlanInfo, nestedOrg)

	var topPlanInfo []byte
	topPlanInfo = protowire.AppendTag(topPlanInfo, 2, protowire.BytesType)
	topPlanInfo = protowire.AppendString(topPlanInfo, "Enterprise")

	var planStart []byte
	planStart = protowire.AppendTag(planStart, 1, protowire.VarintType)
	planStart = protowire.AppendVarint(planStart, 1790000000)

	var planEnd []byte
	planEnd = protowire.AppendTag(planEnd, 1, protowire.VarintType)
	planEnd = protowire.AppendVarint(planEnd, 1792592000)

	var planStatus []byte
	planStatus = protowire.AppendTag(planStatus, 1, protowire.BytesType)
	planStatus = protowire.AppendBytes(planStatus, nestedPlanInfo)
	planStatus = protowire.AppendTag(planStatus, 2, protowire.BytesType)
	planStatus = protowire.AppendBytes(planStatus, planStart)
	planStatus = protowire.AppendTag(planStatus, 3, protowire.BytesType)
	planStatus = protowire.AppendBytes(planStatus, planEnd)
	planStatus = protowire.AppendTag(planStatus, 19, protowire.Fixed64Type)
	planStatus = protowire.AppendFixed64(planStatus, math.Float64bits(42.5))
	planStatus = protowire.AppendTag(planStatus, 20, protowire.Fixed64Type)
	planStatus = protowire.AppendFixed64(planStatus, math.Float64bits(200))
	planStatus = protowire.AppendTag(planStatus, 23, protowire.Fixed64Type)
	planStatus = protowire.AppendFixed64(planStatus, math.Float64bits(150))

	var userStatus []byte
	userStatus = protowire.AppendTag(userStatus, 3, protowire.BytesType)
	userStatus = protowire.AppendString(userStatus, "enterprise-user")
	userStatus = protowire.AppendTag(userStatus, 5, protowire.BytesType)
	userStatus = protowire.AppendString(userStatus, "team-ent-9")
	userStatus = protowire.AppendTag(userStatus, 7, protowire.BytesType)
	userStatus = protowire.AppendString(userStatus, "dev@example.com")
	userStatus = protowire.AppendTag(userStatus, 13, protowire.BytesType)
	userStatus = protowire.AppendBytes(userStatus, planStatus)
	userStatus = protowire.AppendTag(userStatus, 36, protowire.BytesType)
	userStatus = protowire.AppendString(userStatus, "user-ent-1")

	var resp []byte
	resp = protowire.AppendTag(resp, 1, protowire.BytesType)
	resp = protowire.AppendBytes(resp, userStatus)
	resp = protowire.AppendTag(resp, 2, protowire.BytesType)
	resp = protowire.AppendBytes(resp, topPlanInfo)

	status, err := ParseGetUserStatusResponse(resp)
	if err != nil {
		t.Fatalf("ParseGetUserStatusResponse failed: %v", err)
	}
	if status.Plan != "Enterprise" {
		t.Errorf("Plan = %q, want Enterprise", status.Plan)
	}
	if status.OrgID != "org-acme-1" {
		t.Errorf("OrgID = %q, want org-acme-1", status.OrgID)
	}
	if status.OrgName != "Acme Labs" {
		t.Errorf("OrgName = %q, want Acme Labs", status.OrgName)
	}
	if status.ACUConsumed != 42.5 || status.ACULimit != 200 || status.PrimaryACULimit != 150 {
		t.Errorf("ACU = (%v, %v, %v), want (42.5, 200, 150)", status.ACUConsumed, status.ACULimit, status.PrimaryACULimit)
	}
	if got := status.EffectiveACULimit(); got != 200 {
		t.Errorf("EffectiveACULimit() = %v, want 200", got)
	}
	if !status.HasACU() {
		t.Fatal("HasACU() = false, want true")
	}

	signals := map[string]string{
		"daily_quota_remaining_percent":  "0%",
		"weekly_quota_remaining_percent": "0%",
	}
	status.ApplyQuotaSignals(signals)
	if _, exists := signals["daily_quota_remaining_percent"]; exists {
		t.Errorf("ACU-only account must clear daily_quota_remaining_percent, got %q", signals["daily_quota_remaining_percent"])
	}
	if _, exists := signals["weekly_quota_remaining_percent"]; exists {
		t.Errorf("ACU-only account must clear weekly_quota_remaining_percent, got %q", signals["weekly_quota_remaining_percent"])
	}
	for key, want := range map[string]string{
		"plan":                  "Enterprise",
		"acu_consumed":          "42.5",
		"acu_limit":             "200",
		"acu_remaining":         "157.5",
		"acu_remaining_percent": "79%",
		"plan_start":            time.Unix(1790000000, 0).UTC().Format(time.RFC3339),
		"plan_end":              time.Unix(1792592000, 0).UTC().Format(time.RFC3339),
	} {
		if got := signals[key]; got != want {
			t.Errorf("signals[%q] = %q, want %q", key, got, want)
		}
	}
}

func TestParseGetUserStatusResponse_PrimaryACUFallbackAndEdgeCases(t *testing.T) {
	t.Run("primary_acu_limit fallback and over-cap clamp", func(t *testing.T) {
		var planStatus []byte
		planStatus = protowire.AppendTag(planStatus, 19, protowire.Fixed64Type)
		planStatus = protowire.AppendFixed64(planStatus, math.Float64bits(125))
		planStatus = protowire.AppendTag(planStatus, 23, protowire.Fixed64Type)
		planStatus = protowire.AppendFixed64(planStatus, math.Float64bits(100))

		var userStatus []byte
		userStatus = protowire.AppendTag(userStatus, 13, protowire.BytesType)
		userStatus = protowire.AppendBytes(userStatus, planStatus)

		var resp []byte
		resp = protowire.AppendTag(resp, 1, protowire.BytesType)
		resp = protowire.AppendBytes(resp, userStatus)

		status, err := ParseGetUserStatusResponse(resp)
		if err != nil {
			t.Fatalf("ParseGetUserStatusResponse failed: %v", err)
		}
		if got := status.EffectiveACULimit(); got != 100 {
			t.Fatalf("EffectiveACULimit() = %v, want 100", got)
		}
		signals := make(map[string]string)
		status.ApplyQuotaSignals(signals)
		if signals["acu_consumed"] != "125" || signals["acu_limit"] != "100" || signals["acu_remaining"] != "0" || signals["acu_remaining_percent"] != "0%" {
			t.Fatalf("unexpected ACU signals: %v", signals)
		}
	})

	t.Run("uncapped ACU and non-finite guard", func(t *testing.T) {
		var planStatus []byte
		planStatus = protowire.AppendTag(planStatus, 19, protowire.Fixed64Type)
		planStatus = protowire.AppendFixed64(planStatus, math.Float64bits(12.25))
		planStatus = protowire.AppendTag(planStatus, 20, protowire.Fixed64Type)
		planStatus = protowire.AppendFixed64(planStatus, math.Float64bits(math.NaN()))
		planStatus = protowire.AppendTag(planStatus, 23, protowire.Fixed64Type)
		planStatus = protowire.AppendFixed64(planStatus, math.Float64bits(math.Inf(1)))

		var userStatus []byte
		userStatus = protowire.AppendTag(userStatus, 13, protowire.BytesType)
		userStatus = protowire.AppendBytes(userStatus, planStatus)

		var resp []byte
		resp = protowire.AppendTag(resp, 1, protowire.BytesType)
		resp = protowire.AppendBytes(resp, userStatus)

		status, err := ParseGetUserStatusResponse(resp)
		if err != nil {
			t.Fatalf("ParseGetUserStatusResponse failed: %v", err)
		}
		if status.EffectiveACULimit() != 0 {
			t.Fatalf("EffectiveACULimit() = %v, want 0", status.EffectiveACULimit())
		}
		signals := map[string]string{"acu_limit": "999", "acu_remaining": "999", "acu_remaining_percent": "100%"}
		status.ApplyQuotaSignals(signals)
		if signals["acu_consumed"] != "12.25" {
			t.Fatalf("acu_consumed = %q, want 12.25", signals["acu_consumed"])
		}
		for _, key := range []string{"acu_limit", "acu_remaining", "acu_remaining_percent"} {
			if _, exists := signals[key]; exists {
				t.Errorf("uncapped ACU must omit %q, got %q", key, signals[key])
			}
		}
	})

	t.Run("enterprise dollar fields and primary_dollars_limit fallback", func(t *testing.T) {
		var planStatus []byte
		planStatus = protowire.AppendTag(planStatus, 21, protowire.Fixed64Type)
		planStatus = protowire.AppendFixed64(planStatus, math.Float64bits(250.123456))
		planStatus = protowire.AppendTag(planStatus, 24, protowire.Fixed64Type)
		planStatus = protowire.AppendFixed64(planStatus, math.Float64bits(1000.5))

		var userStatus []byte
		userStatus = protowire.AppendTag(userStatus, 13, protowire.BytesType)
		userStatus = protowire.AppendBytes(userStatus, planStatus)

		var resp []byte
		resp = protowire.AppendTag(resp, 1, protowire.BytesType)
		resp = protowire.AppendBytes(resp, userStatus)

		status, err := ParseGetUserStatusResponse(resp)
		if err != nil {
			t.Fatalf("ParseGetUserStatusResponse failed: %v", err)
		}
		if !status.HasDollars() || status.HasACU() {
			t.Fatalf("HasDollars=%v HasACU=%v, want true/false", status.HasDollars(), status.HasACU())
		}
		if got := status.EffectiveDollarsLimit(); got != 1000.5 {
			t.Fatalf("EffectiveDollarsLimit() = %v, want 1000.5", got)
		}
		signals := map[string]string{
			"daily_quota_remaining_percent":  "0%",
			"weekly_quota_remaining_percent": "0%",
			"acu_consumed":                   "10",
		}
		status.ApplyQuotaSignals(signals)
		for _, stale := range []string{"daily_quota_remaining_percent", "weekly_quota_remaining_percent", "acu_consumed"} {
			if _, exists := signals[stale]; exists {
				t.Errorf("dollar-billed account must clear stale %q", stale)
			}
		}
		for key, want := range map[string]string{
			"dollars_consumed":          "250.123456",
			"dollars_limit":             "1000.5",
			"dollars_remaining":         "750.376544",
			"dollars_remaining_percent": "75%",
		} {
			if got := signals[key]; got != want {
				t.Errorf("signals[%q] = %q, want %q", key, got, want)
			}
		}
	})

	t.Run("invalid ACU or dollar consumption with positive cap omits remaining balance", func(t *testing.T) {
		cases := []struct {
			name        string
			consumedTag protowire.Number
			limitTag    protowire.Number
			prefix      string
			badValue    float64
		}{
			{name: "acu NaN", consumedTag: 19, limitTag: 20, prefix: "acu", badValue: math.NaN()},
			{name: "acu +Inf", consumedTag: 19, limitTag: 20, prefix: "acu", badValue: math.Inf(1)},
			{name: "acu negative", consumedTag: 19, limitTag: 20, prefix: "acu", badValue: -5},
			{name: "dollars NaN", consumedTag: 21, limitTag: 22, prefix: "dollars", badValue: math.NaN()},
			{name: "dollars -Inf", consumedTag: 21, limitTag: 22, prefix: "dollars", badValue: math.Inf(-1)},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var planStatus []byte
				planStatus = protowire.AppendTag(planStatus, tc.consumedTag, protowire.Fixed64Type)
				planStatus = protowire.AppendFixed64(planStatus, math.Float64bits(tc.badValue))
				planStatus = protowire.AppendTag(planStatus, tc.limitTag, protowire.Fixed64Type)
				planStatus = protowire.AppendFixed64(planStatus, math.Float64bits(200))

				var userStatus []byte
				userStatus = protowire.AppendTag(userStatus, 13, protowire.BytesType)
				userStatus = protowire.AppendBytes(userStatus, planStatus)

				var resp []byte
				resp = protowire.AppendTag(resp, 1, protowire.BytesType)
				resp = protowire.AppendBytes(resp, userStatus)

				status, err := ParseGetUserStatusResponse(resp)
				if err != nil {
					t.Fatalf("ParseGetUserStatusResponse failed: %v", err)
				}
				signals := map[string]string{
					tc.prefix + "_consumed":          "10",
					tc.prefix + "_remaining":         "190",
					tc.prefix + "_remaining_percent": "95%",
				}
				status.ApplyQuotaSignals(signals)
				if got := signals[tc.prefix+"_limit"]; got != "200" {
					t.Errorf("%s_limit = %q, want 200", tc.prefix, got)
				}
				for _, suffix := range []string{"_consumed", "_remaining", "_remaining_percent"} {
					if got, exists := signals[tc.prefix+suffix]; exists {
						t.Errorf("invalid consumption must omit %s%s, got %q", tc.prefix, suffix, got)
					}
				}
			})
		}

		// Direct struct construction with NaN consumption must behave identically.
		direct := &DevinUserStatus{ACUConsumed: math.NaN(), ACULimit: 200}
		directSignals := map[string]string{"acu_remaining": "200", "acu_remaining_percent": "100%"}
		direct.ApplyQuotaSignals(directSignals)
		if directSignals["acu_limit"] != "200" {
			t.Errorf("direct acu_limit = %q, want 200", directSignals["acu_limit"])
		}
		for _, key := range []string{"acu_consumed", "acu_remaining", "acu_remaining_percent"} {
			if got, exists := directSignals[key]; exists {
				t.Errorf("direct NaN consumption must omit %q, got %q", key, got)
			}
		}
	})
}
