package management

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestModelQuotaObservationPayloadOmitsUnsupportedProviders(t *testing.T) {
	states := map[string]*coreauth.ModelState{
		"grok-4": {
			Quota: coreauth.QuotaState{
				ObservedAt: time.Unix(10, 0),
				Signals:    map[string]string{"X-Ratelimit-Remaining-Requests": "1"},
			},
		},
	}
	if got := modelQuotaObservationPayload("grok", states); len(got) != 0 {
		t.Fatalf("unsupported provider returned model observations: %#v", got)
	}
	for _, provider := range []string{"gemini", "gemini-interactions", "openai", "openai-compatibility", "plugin-provider"} {
		if got := modelQuotaObservationPayload(provider, states); len(got) != 0 {
			t.Fatalf("provider %q returned model observations: %#v", provider, got)
		}
	}
}

func TestModelQuotaObservationPayloadSkipsNilAndEmptyStates(t *testing.T) {
	states := map[string]*coreauth.ModelState{
		"nil":   nil,
		"empty": &coreauth.ModelState{},
		"observed": &coreauth.ModelState{Quota: coreauth.QuotaState{
			ObservedAt: time.Unix(10, 0),
			Signals:    map[string]string{"X-Codex-Plan-Type": "pro"},
		}},
	}
	got := modelQuotaObservationPayload("codex", states)
	if len(got) != 1 {
		t.Fatalf("model observations = %#v, want only observed state", got)
	}
	if _, ok := got["observed"]; !ok {
		t.Fatalf("observed model quota missing: %#v", got)
	}
}

func TestQuotaObservationPayloadExcludesCooldownState(t *testing.T) {
	payload := quotaObservationPayload(coreauth.QuotaState{
		Exceeded:      true,
		Reason:        "credential_quota",
		NextRecoverAt: time.Unix(20, 0),
		BackoffLevel:  3,
		ObservedAt:    time.Unix(10, 0),
		Signals:       map[string]string{"X-Codex-Plan-Type": "pro"},
	})
	if _, ok := payload["exceeded"]; ok {
		t.Fatalf("cooldown exceeded leaked: %#v", payload)
	}
	if _, ok := payload["reason"]; ok {
		t.Fatalf("cooldown reason leaked: %#v", payload)
	}
	if _, ok := payload["next_recover_at"]; ok {
		t.Fatalf("cooldown recovery leaked: %#v", payload)
	}
	if _, ok := payload["backoff_level"]; ok {
		t.Fatalf("cooldown backoff leaked: %#v", payload)
	}
}

func TestAuthFileEntryRetainsQuotaObservationAcrossFileDisableAndReenable(t *testing.T) {
	ctx := coreauth.WithSkipPersist(context.Background())
	authDir := t.TempDir()
	fileName := "claude-quota-disable.json"
	filePath := filepath.Join(authDir, fileName)

	writeSnapshot := func(raw string, disabled bool, status coreauth.Status) *coreauth.Auth {
		t.Helper()
		if errWrite := os.WriteFile(filePath, []byte(raw), 0o600); errWrite != nil {
			t.Fatalf("write auth file: %v", errWrite)
		}
		a := &coreauth.Auth{
			ID:       fileName,
			FileName: fileName,
			Provider: "claude",
			Disabled: disabled,
			Status:   status,
			Attributes: map[string]string{
				coreauth.AttributePath: filePath,
			},
			Metadata: map[string]any{
				"type":          "claude",
				"email":         "alice@example.com",
				"access_token":  "tok-1",
				"refresh_token": "rt-1",
				"disabled":      disabled,
			},
		}
		a.BindFileSnapshot(filePath, []byte(raw))
		return a
	}

	manager := coreauth.NewManager(nil, nil, nil)
	if _, errRegister := manager.Register(ctx, writeSnapshot(
		`{"type":"claude","email":"alice@example.com","access_token":"tok-1","refresh_token":"rt-1","disabled":false}`,
		false,
		coreauth.StatusActive,
	)); errRegister != nil {
		t.Fatalf("Register() error = %v", errRegister)
	}

	reqCtx := internallogging.WithResponseHeadersHolder(ctx)
	internallogging.SetResponseHeaders(reqCtx, http.Header{
		"Anthropic-Ratelimit-Unified-Status":         []string{"allowed"},
		"Anthropic-Ratelimit-Unified-5h-Utilization": []string{"0.61"},
	})
	manager.MarkResult(reqCtx, coreauth.Result{
		AuthID:   fileName,
		Provider: "claude",
		Model:    "claude-sonnet-4-6",
		Success:  true,
	})

	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: authDir}, manager)
	assertQuota := func(stage string, wantDisabled bool) {
		t.Helper()
		current, ok := manager.GetByID(fileName)
		if !ok || current == nil {
			t.Fatalf("%s: auth missing", stage)
		}
		entry := h.buildAuthFileEntryLocked(current, authFileQuotaContext{})
		if entry == nil {
			t.Fatalf("%s: buildAuthFileEntryLocked returned nil", stage)
		}
		if entry["disabled"] != wantDisabled {
			t.Fatalf("%s: disabled = %v, want %v", stage, entry["disabled"], wantDisabled)
		}
		quotaPayload, okQuota := entry["quota"].(gin.H)
		if !okQuota {
			t.Fatalf("%s: unexpected quota payload type %T: %#v", stage, entry["quota"], entry["quota"])
		}
		if _, hasObservedAt := quotaPayload["observed_at"]; !hasObservedAt {
			t.Fatalf("%s: quota.observed_at missing: %#v", stage, quotaPayload)
		}
		signals, _ := quotaPayload["signals"].(map[string]string)
		if signals["Anthropic-Ratelimit-Unified-5h-Utilization"] != "0.61" {
			t.Fatalf("%s: quota.signals = %#v, want 5h utilization 0.61", stage, signals)
		}
	}

	if _, errDisable := manager.Update(ctx, writeSnapshot(
		`{"type":"claude","email":"alice@example.com","access_token":"tok-1","refresh_token":"rt-1","disabled":true}`,
		true,
		coreauth.StatusDisabled,
	)); errDisable != nil {
		t.Fatalf("Update(disable) error = %v", errDisable)
	}
	assertQuota("after disable", true)

	if _, errReenable := manager.Update(ctx, writeSnapshot(
		`{"type":"claude","email":"alice@example.com","access_token":"tok-1","refresh_token":"rt-1","disabled":false}`,
		false,
		coreauth.StatusActive,
	)); errReenable != nil {
		t.Fatalf("Update(re-enable) error = %v", errReenable)
	}
	assertQuota("after re-enable", false)
}
