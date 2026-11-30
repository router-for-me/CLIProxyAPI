package auth

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestAICodeCatalogExactIDAndDeclaredThinkingVariants(t *testing.T) {
	cfg, ok := ParseAICodeConfig([]byte(`{
        "available_models":[{"model_id":"next","supported_thinking_levels":[2,4,6]}],
        "available_experiences":[
            {"name":"exp-variant","model":{"model_id":"next-high","base_model_id":"next","generation_config":{"max_output_tokens":3000,"thinking_config":{"thinking_level":4,"thinking_budget":0,"include_thoughts":false}},"agy_supported_mime_types":["audio/wav"]},"surface_config":{"client_model_enum_name":"MODEL_PLACEHOLDER_M18"}},
            {"name":"exp-exact","model":{"model_id":"next"},"surface_config":{"client_model_enum_name":"MODEL_GEMINI_3_FLASH"}},
            {"name":"exp-hidden","model":{"model_id":"next-low","is_internal":true},"surface_config":{"client_model_enum_name":"MODEL_PLACEHOLDER_M37"}}
        ],
        "agy_surface_config":{"agent_experiences":{"default_experience":"exp-exact"},"audio_transcription_experiences":{"default_experience":"exp-audio"}}
    }`))
	if !ok {
		t.Fatal("could not decode fixture")
	}
	got := cfg.AvailableExperiences[0].Model.GenerationConfig
	if got == nil || got.MaxOutputTokens != 3000 || got.ThinkingLevel != "high" || got.ThinkingBudget == nil || *got.ThinkingBudget != 0 || got.IncludeThoughts == nil || *got.IncludeThoughts {
		t.Fatalf("generation config = %+v", got)
	}
	hints, err := BuildAICodeCatalogHints(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ModelToExperience["next"] != "exp-exact" || hints.AICodeExperiences["next"] != "exp-exact" {
		t.Fatalf("base alias replaced exact ID: %v / %v", cfg.ModelToExperience, hints.AICodeExperiences)
	}
	if len(hints.ThinkingGroups["next"]) != 1 || hints.ThinkingGroups["next"]["high"] != 3000 {
		t.Fatalf("thinking groups = %+v", hints.ThinkingGroups)
	}
	if _, accepted := hints.CatalogModels["next-low"]; accepted {
		t.Fatal("published internal model")
	}
	if got := hints.AICodeSurfaceConfig.DefaultExperienceForRequestType("audio_transcription"); got != "exp-audio" {
		t.Fatalf("audio experience = %q", got)
	}
}

func TestAICodeNonEmptyGatesAndQuotaEnums(t *testing.T) {
	if _, ok := ParseAICodeConfig([]byte(`{}`)); ok {
		t.Fatal("empty config accepted")
	}
	if _, ok := ParseAICodeLicenses([]byte(`{"licenses":[{}]}`)); ok {
		t.Fatal("empty license accepted")
	}
	if _, ok := ParseAICodeQuotaStatus([]byte(`{"quota_summary":{}}`)); ok {
		t.Fatal("empty quota accepted")
	}
	base := AntigravityModelCapabilityHints{ModelIDs: map[string]struct{}{"known": {}}, AICodeUserTier: "verified"}
	retained := MergeAICodeConfigIntoCapabilityHints(base, &AICodeConfigResponse{}, &AICodeLicensesResponse{}, true)
	if len(retained.ModelIDs) != 1 || retained.AICodeUserTier != "verified" {
		t.Fatalf("empty data replaced verified hints: %+v", retained)
	}
	licenses, ok := ParseAICodeLicenses([]byte(`{"licenses":[{"user_tier":"paid-tier","tier_display_name":"Paid","upgrade_subscription":{"button_text":"Upgrade"}}]}`))
	if !ok || licenses.PrimaryUserTier() != "paid-tier" || licenses.Licenses[0].UpgradeSubscription.ButtonText != "Upgrade" {
		t.Fatalf("licenses = %+v", licenses)
	}
	got, ok := ParseAICodeQuotaStatus([]byte(`{"buckets":[{"quota_type":1,"remaining_fraction":"0.75","model":{"model_id":"next"}}],"quota_summary":{"banked_resets":[{"reset_id":"reset-a","ineligible_reason":1}]},"available_credits":[{"credit_type":1,"credit_amount":"15"},{"credit_type":4},{"credit_type":"GOOGLE_ONE_HELIUM"}]}`))
	if !ok || len(got.AvailableCredits) != 1 || got.AvailableCredits[0].CreditType != "GOOGLE_ONE_AI" || got.Buckets[0].QuotaType != "REQUESTS" || got.Buckets[0].RemainingFraction != 0.75 || got.Buckets[0].ModelID != "next" || got.QuotaSummary.BankedResets[0].IneligibleReason != "USAGE_BELOW_THRESHOLD" {
		t.Fatalf("wrong quota enum or aliases: %+v", got)
	}
}

func TestAntigravityCatalogProjectEncodingAndResponseLimit(t *testing.T) {
	const project = "project with a quote: \" and newline\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(io.LimitReader(r.Body, 1024))
		if errRead != nil || !ojson.ValidBytes(body) || ojson.GetBytes(body, "project").Str != strings.TrimSpace(project) {
			t.Errorf("project was not encoded as a JSON string: %q", body)
		}
		for range 9 {
			if _, errWrite := io.WriteString(w, strings.Repeat(" ", 1<<20)); errWrite != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	_, status := FetchAntigravityAvailableModels(t.Context(), AntigravityModelProbeRequest{
		BaseURLs: []string{server.URL}, AccessToken: "fixture", ProxyURL: "direct", ProjectID: project,
	})
	if status != AntigravityProbeStatusTransientError {
		t.Fatalf("oversized catalog status = %v", status)
	}
}
