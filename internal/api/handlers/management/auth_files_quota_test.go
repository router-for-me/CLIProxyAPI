package management

import (
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestQuotaObservationPayloadExposesNormalizedPluginWindows(t *testing.T) {
	quota := coreauth.QuotaState{Routing: &coreauth.RoutingQuotaSnapshot{ObservedAt: time.Now(), Windows: []coreauth.RoutingQuotaWindow{{Name: "Weekly", PeriodSeconds: 604800, ResetAt: time.Now().Add(time.Hour)}}}}
	payload := quotaObservationPayloadForProvider("zcode", quota, true)
	snapshot, ok := payload["routing"].(*coreauth.RoutingQuotaSnapshot)
	if !ok || len(snapshot.Windows) != 1 {
		t.Fatalf("missing plugin routing quota: %v", payload)
	}
	snapshot.Windows[0].Name = "changed"
	if quota.Routing.Windows[0].Name != "Weekly" {
		t.Fatal("management response shares mutable quota state")
	}
}

func TestAuthFileRoutingQuotaIsV8Only(t *testing.T) {
	h := &Handler{}
	for _, provider := range []string{"codex", "zcode"} {
		a := &coreauth.Auth{ID: "routing-surface", Provider: provider, Attributes: map[string]string{"runtime_only": "true"}, Quota: coreauth.QuotaState{
			Routing: &coreauth.RoutingQuotaSnapshot{ObservedAt: time.Now()},
		}}
		for _, v8 := range []bool{false, true} {
			entry := h.buildAuthFileEntry(a, authFileQuotaContext{v8: v8})
			if entry == nil {
				t.Fatal("missing auth entry")
			}
			_, hasRouting := entry["quota"].(gin.H)["routing"]
			if hasRouting != v8 {
				t.Fatalf("provider=%s v8=%v routing=%v", provider, v8, hasRouting)
			}
		}
		if a.Quota.Routing == nil {
			t.Fatal("serializer mutated routing state")
		}
	}
}

func TestModelQuotaObservationPayloadOmitsUnsupportedProviders(t *testing.T) {
	states := map[string]*coreauth.ModelState{
		"grok-4": {
			Quota: coreauth.QuotaState{
				ObservedAt: time.Unix(10, 0),
				Signals:    map[string]string{"X-Ratelimit-Remaining-Requests": "1"},
			},
		},
	}
	if got := modelQuotaObservationPayload("grok", states, false); len(got) != 0 {
		t.Fatalf("unsupported provider returned model observations: %#v", got)
	}
	for _, provider := range []string{"gemini", "gemini-interactions", "openai", "openai-compatibility", "plugin-provider"} {
		if got := modelQuotaObservationPayload(provider, states, false); len(got) != 0 {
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
	got := modelQuotaObservationPayload("codex", states, false)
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
