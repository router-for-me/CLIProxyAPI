package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityTask4ReviewFindings(t *testing.T) {
	makePaidAuth := func(id string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{
			ID:                id,
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Status:            cliproxyauth.StatusActive,
			Metadata: map[string]any{
				"access_token":  "broad-tok-" + id,
				"refresh_token": "rt-" + id,
				"project_id":    "proj-" + id,
				"paid_tier":     "g1-pro-tier",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
	}

	t.Run("Finding2_SafetySettingsPreFinalizationOverridePreservedAndUnrepresentableErrors", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var seenAICodeBody []byte
		var upstreamCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-tok-safety","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			}
			upstreamCalls.Add(1)
			body, _ := io.ReadAll(req.Body)
			seenAICodeBody = append([]byte(nil), body...)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`)),
			}, nil
		})

		// Subcase A: Vertex numeric 1..4 normalize BEFORE FinalizePayloadDoc, and user
		// Payload.Override on safetySettings.0.threshold wins as the final barrier.
		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "gemini-2.5-flash", Protocol: "antigravity"}},
					Params: map[string]any{"safetySettings.0.threshold": "BLOCK_NONE"},
				}},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := makePaidAuth("finding2-ok")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

		_, errOK := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model: "gemini-2.5-flash",
			Payload: []byte(`{
				"contents":[{"role":"user","parts":[{"text":"hi"}]}],
				"safetySettings":[
					{"category":1,"threshold":"BLOCK_LOW_AND_ABOVE"},
					{"category":"HARM_CATEGORY_DANGEROUS_CONTENT","threshold":"BLOCK_ONLY_HIGH"}
				]
			}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
		if errOK != nil {
			t.Fatalf("Execute(valid safetySettings) error = %v", errOK)
		}
		if got := ojson.GetBytesNoCopy(seenAICodeBody, "safetySettings.0.category").String(); got != "HARM_CATEGORY_HATE_SPEECH" {
			t.Fatalf("safetySettings.0.category = %q, want HARM_CATEGORY_HATE_SPEECH (body=%s)", got, string(seenAICodeBody))
		}
		if got := ojson.GetBytesNoCopy(seenAICodeBody, "safetySettings.0.threshold").String(); got != "BLOCK_NONE" {
			t.Fatalf("safetySettings.0.threshold = %q, want BLOCK_NONE from FinalizePayloadDoc override", got)
		}
		if got := ojson.GetBytesNoCopy(seenAICodeBody, "safetySettings.1.category").String(); got != "HARM_CATEGORY_DANGEROUS_CONTENT" {
			t.Fatalf("safetySettings.1.category = %q, want HARM_CATEGORY_DANGEROUS_CONTENT", got)
		}

		// Subcase B: Unrepresentable Vertex 5..10 (CIVIC_INTEGRITY, JAILBREAK, numeric 5, numeric 10)
		// must return an explicit error before any upstream call instead of silently remapping.
		upstreamCalls.Store(0)
		for _, badCat := range []string{`"HARM_CATEGORY_CIVIC_INTEGRITY"`, `"HARM_CATEGORY_JAILBREAK"`, `5`, `10`, `"HARM_CATEGORY_UNKNOWN"`} {
			_, errBad := exec.Execute(ctx, auth, cliproxyexecutor.Request{
				Model: "gemini-2.5-flash",
				Payload: []byte(`{
					"contents":[{"role":"user","parts":[{"text":"hi"}]}],
					"safetySettings":[{"category":` + badCat + `,"threshold":"BLOCK_NONE"}]
				}`),
			}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
			if errBad == nil {
				t.Fatalf("Execute(unrepresentable category %s) succeeded, want explicit error", badCat)
			}
			var sErr statusErr
			if !errors.As(errBad, &sErr) || sErr.code != http.StatusBadRequest {
				t.Fatalf("Execute(unrepresentable category %s) err = %T %v, want 400 statusErr", badCat, errBad, errBad)
			}
		}
		if upstreamCalls.Load() != 0 {
			t.Fatalf("unrepresentable safetySettings triggered %d upstream calls, want 0", upstreamCalls.Load())
		}

		// A native SDK producer is explicit. The same overlapping numbers must still
		// be rejected above on the mixed Gemini/Vertex-compatible path.
		nativeExec := NewAntigravityExecutor(&config.Config{Antigravity: cfg.Antigravity})
		_, errNative := nativeExec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model: "gemini-2.5-flash",
			Payload: []byte(`{
				"request":{
					"contents":[{"role":"user","parts":[{"text":"hi"}]}],
					"safety_settings":[
						{"category":7,"threshold":"BLOCK_LOW_AND_ABOVE"},
						{"category":"8","threshold":"BLOCK_LOW_AND_ABOVE"},
						{"category":9,"threshold":"BLOCK_LOW_AND_ABOVE"},
						{"category":10,"threshold":"BLOCK_LOW_AND_ABOVE"}
					]
				}
			}`),
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatAntigravity, AntigravityNativeSafetyEnums: true,
		})
		if errNative != nil {
			t.Fatalf("Execute(native safetySettings) error: %v", errNative)
		}
		for i, want := range []string{"HARASSMENT", "HATE_SPEECH", "SEXUALLY_EXPLICIT", "DANGEROUS_CONTENT"} {
			path := fmt.Sprintf("safetySettings.%d", i)
			if got := ojson.GetBytesNoCopy(seenAICodeBody, path+".category").String(); got != "HARM_CATEGORY_"+want {
				t.Errorf("%s.category = %q, want HARM_CATEGORY_%s", path, got, want)
			}
			if got := ojson.GetBytesNoCopy(seenAICodeBody, path+".threshold").String(); got != "BLOCK_LOW_AND_ABOVE" {
				t.Errorf("%s.threshold = %q, want unchanged blocking threshold", path, got)
			}
		}
	})

	t.Run("Finding3_LocationBlockedBounded1hTTLAndGenerationSafeClear", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)

		baseTime := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
		var clockMu sync.Mutex
		currentNow := baseTime
		origNow := antigravityNow
		antigravityNow = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return currentNow
		}
		t.Cleanup(func() { antigravityNow = origNow })

		exec := NewAntigravityExecutor(&config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		})
		auth := makePaidAuth("finding3-ttl")

		// Concurrent request A starts at generation 0.
		genA := exec.aicodeLocationBlockedGeneration(auth)
		if genA != 0 {
			t.Fatalf("initial generation = %d, want 0", genA)
		}

		// Request B hits LOCATION_NOT_ELIGIBLE -> generation advances to 1.
		exec.markAICodeLocationBlocked(auth, "CN")
		genB := exec.aicodeLocationBlockedGeneration(auth)
		if genB <= genA {
			t.Fatalf("generation after mark = %d, want > %d", genB, genA)
		}

		// Request A finishes with stale genA -> MUST NOT clear request B's newer block.
		exec.clearAICodeLocationBlockedIfGeneration(auth, genA)
		if !exec.isAICodeLocationBlocked(auth) {
			t.Fatal("stale generation clear wiped a newer LOCATION_NOT_ELIGIBLE block")
		}

		// Still blocked at 59m59s.
		clockMu.Lock()
		currentNow = baseTime.Add(59*time.Minute + 59*time.Second)
		clockMu.Unlock()
		if !exec.isAICodeLocationBlocked(auth) {
			t.Fatal("expected location block still active at 59m59s")
		}

		// Expired at 1h+1s so re-probe is allowed.
		clockMu.Lock()
		currentNow = baseTime.Add(time.Hour + time.Second)
		clockMu.Unlock()
		if exec.isAICodeLocationBlocked(auth) {
			t.Fatal("expected location block to expire after 1h TTL for bounded re-probe")
		}

		// Matching generation clear succeeds cleanly when active.
		exec.markAICodeLocationBlocked(auth, "CN")
		genC := exec.aicodeLocationBlockedGeneration(auth)
		exec.clearAICodeLocationBlockedIfGeneration(auth, genC)
		if exec.isAICodeLocationBlocked(auth) {
			t.Fatal("expected matching-generation clear to release location block")
		}
	})

	t.Run("Finding4_PostFirstByteSSELocationNotEligibleRecordsBlockWithoutReplayOrCredentialPenalty", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var aicodeCalls, v1internalCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-tok-pfb","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:streamGenerateContent?alt=sse":
				aicodeCalls.Add(1)
				sse := "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"partial chunk\"}]}}]}\n\n" +
					"data: {\"error\":{\"code\":403,\"status\":\"PERMISSION_DENIED\",\"details\":[{\"@type\":\"type.googleapis.com/google.rpc.ErrorInfo\",\"reason\":\"LOCATION_NOT_ELIGIBLE\",\"metadata\":{\"detected_location\":\"CN\"}}]}}\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			case "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent":
				v1internalCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"subsequent v1internal ok"}]},"finishReason":"STOP"}]}}`)),
				}, nil
			default:
				t.Fatalf("unexpected URL: %s", req.URL.String())
				return nil, nil
			}
		})

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		}
		exec := NewAntigravityExecutor(cfg)
		mgr := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
		mgr.RegisterExecutor(exec)

		auth := makePaidAuth("finding4-pfb-sse")
		if _, errReg := mgr.Register(context.Background(), auth); errReg != nil {
			t.Fatalf("Register: %v", errReg)
		}
		registerAntigravityTestModels(t, auth.ID, "gemini-2.5-flash")

		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		chunks, errStream := mgr.ExecuteStream(ctx, []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"stream me"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini, Stream: true})
		if errStream != nil {
			t.Fatalf("ExecuteStream initial err = %v", errStream)
		}

		var gotText bool
		var streamErr error
		for ch := range chunks.Chunks {
			if len(ch.Payload) > 0 && strings.Contains(string(ch.Payload), "partial chunk") {
				gotText = true
			}
			if ch.Err != nil {
				streamErr = ch.Err
			}
		}
		if !gotText {
			t.Fatal("expected first-byte partial chunk delivered downstream")
		}
		if streamErr == nil {
			t.Fatal("expected terminal error after post-first-byte LOCATION_NOT_ELIGIBLE")
		}
		if aicodeCalls.Load() != 1 || v1internalCalls.Load() != 0 {
			t.Fatalf("calls during post-first-byte stream: aicode=%d v1internal=%d, want 1/0 (no replay)", aicodeCalls.Load(), v1internalCalls.Load())
		}
		if !exec.isAICodeLocationBlocked(auth) {
			t.Fatal("expected post-first-byte SSE LOCATION_NOT_ELIGIBLE to record aicodeLocationBlockedCache")
		}

		// Manager.MarkResult MUST NOT mark the credential unavailable or disabled.
		stored, ok := mgr.GetByID(auth.ID)
		if !ok || stored == nil {
			t.Fatal("missing auth in Manager")
		}
		if stored.Unavailable || stored.Disabled {
			t.Fatalf("Manager penalized credential after post-first-byte LOCATION_NOT_ELIGIBLE: unavailable=%v disabled=%v", stored.Unavailable, stored.Disabled)
		}

		// Next request on the same Manager seamlessly routes to v1internal without hitting aicode.
		resp2, err2 := mgr.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"next turn"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
		if err2 != nil {
			t.Fatalf("subsequent Execute error = %v", err2)
		}
		if !strings.Contains(string(resp2.Payload), "subsequent v1internal ok") {
			t.Fatalf("subsequent Execute payload = %s", string(resp2.Payload))
		}
		if aicodeCalls.Load() != 1 || v1internalCalls.Load() != 1 {
			t.Fatalf("post-block calls: aicode=%d v1internal=%d, want 1/1", aicodeCalls.Load(), v1internalCalls.Load())
		}
	})

	t.Run("Finding5And6_Strict06Section193AndStructuredReasonPrecedenceInInferenceAndCredits", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)

		exec := NewAntigravityExecutor(&config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		})

		cases := []struct {
			name          string
			statusCode    int
			body          string
			wantFallback  bool
			wantScopeCool bool
			wantLocBlock  bool
		}{
			{
				name:         "http_400_permission_denied_never_falls_back",
				statusCode:   http.StatusBadRequest,
				body:         `{"error":{"code":400,"status":"PERMISSION_DENIED","message":"bad req"}}`,
				wantFallback: false,
			},
			{
				name:         "http_500_permission_denied_never_falls_back",
				statusCode:   http.StatusInternalServerError,
				body:         `{"error":{"code":500,"status":"PERMISSION_DENIED","message":"internal"}}`,
				wantFallback: false,
			},
			{
				name:         "http_403_mixed_TOS_VIOLATION_and_SCOPE_INSUFFICIENT_strict_denial_wins",
				statusCode:   http.StatusForbidden,
				body:         `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
				wantFallback: false,
			},
			{
				name:         "http_403_mixed_AI_POLICY_REQUIRED_and_LOCATION_NOT_ELIGIBLE_strict_denial_wins",
				statusCode:   http.StatusForbidden,
				body:         `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE"}]}}`,
				wantFallback: false,
			},
			{
				name:         "http_403_BILLING_DISABLED_strict_denial_never_falls_back",
				statusCode:   http.StatusForbidden,
				body:         `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"BILLING_DISABLED"}]}}`,
				wantFallback: false,
			},
			{
				name:         "http_403_pure_ACCESS_TOKEN_SCOPE_INSUFFICIENT_preserves_refusal",
				statusCode:   http.StatusForbidden,
				body:         `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
				wantFallback: false,
			},
			{
				name:         "http_403_pure_LOCATION_NOT_ELIGIBLE_preserves_refusal",
				statusCode:   http.StatusForbidden,
				body:         `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]}}`,
				wantFallback: false,
			},
			{
				name:         "http_403_zero_ErrorInfo_PERMISSION_DENIED_preserves_refusal",
				statusCode:   http.StatusForbidden,
				body:         `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"backend denied"}}`,
				wantFallback: false,
			},
			{
				name:         "inband_http200_code7_explicit_PERMISSION_DENIED_zero_ErrorInfo_never_falls_back",
				statusCode:   0,
				body:         `{"error":{"code":7,"status":"PERMISSION_DENIED","message":"grpc perm denied"}}`,
				wantFallback: false,
			},
			{
				name:         "inband_http200_code7_missing_status_rejected",
				statusCode:   0,
				body:         `{"error":{"code":7,"message":"no status field"}}`,
				wantFallback: false,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityAICodeCaches()
				auth := makePaidAuth("prec-" + tc.name)
				_, got := exec.shouldFallbackAICodeToV1Internal(auth, tc.statusCode, tc.statusCode, []byte(tc.body))
				if got != tc.wantFallback {
					t.Fatalf("shouldFallbackAICodeToV1Internal() = %v, want %v", got, tc.wantFallback)
				}
				if gotScope := exec.isInAICodeScopeCooldown(auth, antigravityNow()); gotScope != tc.wantScopeCool {
					t.Fatalf("isInAICodeScopeCooldown = %v, want %v", gotScope, tc.wantScopeCool)
				}
				if gotLoc := exec.isAICodeLocationBlocked(auth); gotLoc != tc.wantLocBlock {
					t.Fatalf("isAICodeLocationBlocked = %v, want %v", gotLoc, tc.wantLocBlock)
				}
			})
		}
	})

	t.Run("Finding8_SharedScopeCooldownAndCrossEvictionHook", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)

		now := time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC)
		origNow := antigravityNow
		antigravityNow = func() time.Time { return now }
		t.Cleanup(func() { antigravityNow = origNow })

		exec := NewAntigravityExecutor(&config.Config{})
		auth := makePaidAuth("finding8-shared")
		key := antigravityAICodeCacheKey(auth)
		setAICodeCachedToken(key, "cached-exec-tok", now.Add(time.Hour))

		// Marking cooldown from helps (e.g. model probe) immediately evicts executor's token cache
		// and makes executor observe the 1h cooldown.
		helps.MarkAntigravityAICodeScopeMissing(key, now, time.Hour)
		if _, ok := aicodeAccessTokenCache.Get(key); ok {
			t.Fatal("expected helps eviction hook to evict executor aicodeAccessTokenCache")
		}
		if !exec.isInAICodeScopeCooldown(auth, now.Add(59*time.Minute)) {
			t.Fatal("expected executor to observe shared scope cooldown from helps")
		}
	})

	t.Run("Finding9_PaidTierHardGateAndBusinessBypass", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		}
		exec := NewAntigravityExecutor(cfg)

		// Consumer auth with ONLY generic user_tier, current_tier, or free-tier MUST NOT route to aicode.
		for _, tc := range []struct {
			name string
			meta map[string]any
		}{
			{name: "no_tier", meta: map[string]any{"access_token": "tok", "refresh_token": "rt-nt", "project_id": "p1", "expired": time.Now().Add(time.Hour).Format(time.RFC3339)}},
			{name: "only_user_tier", meta: map[string]any{"access_token": "tok", "refresh_token": "rt-ut", "project_id": "p1", "user_tier": "g1-pro-tier", "expired": time.Now().Add(time.Hour).Format(time.RFC3339)}},
			{name: "only_current_tier", meta: map[string]any{"access_token": "tok", "refresh_token": "rt-ct", "project_id": "p1", "current_tier": "g1-pro-tier", "expired": time.Now().Add(time.Hour).Format(time.RFC3339)}},
			{name: "free_tier_paid_tier", meta: map[string]any{"access_token": "tok", "refresh_token": "rt-ft", "project_id": "p1", "paid_tier": "free-tier", "expired": time.Now().Add(time.Hour).Format(time.RFC3339)}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var aicodeHits, v1internalHits atomic.Int32
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if strings.Contains(req.URL.Host, "aicode.googleapis.com") {
						aicodeHits.Add(1)
					} else {
						v1internalHits.Add(1)
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"v1i"}]},"finishReason":"STOP"}]}}`)),
					}, nil
				})
				auth := &cliproxyauth.Auth{ID: "f9-" + tc.name, Provider: "antigravity", Metadata: tc.meta}
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
				if _, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
					Model:   "gemini-2.5-flash",
					Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
				}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini}); errExec != nil {
					t.Fatalf("Execute(%s) error = %v", tc.name, errExec)
				}
				if aicodeHits.Load() != 0 || v1internalHits.Load() != 1 {
					t.Fatalf("%s hits aicode=%d v1internal=%d, want 0/1 (paidTier gate must block consumer AICode)", tc.name, aicodeHits.Load(), v1internalHits.Load())
				}
				// Without project_id, ShouldPrepareRequestAuth must be true so loadCodeAssist resolves paidTier.
				authNoProj := auth.Clone()
				delete(authNoProj.Metadata, "project_id")
				if !exec.ShouldPrepareRequestAuth(authNoProj) {
					t.Fatalf("%s ShouldPrepareRequestAuth without project_id = false, want true", tc.name)
				}
			})
		}

		// Business auth modes bypass consumer paidTier gate.
		for _, mode := range []string{"business_licensed_enterprise", "business_agent_platform_paygo"} {
			authBiz := &cliproxyauth.Auth{
				ID:       "f9-biz-" + mode,
				Provider: "antigravity",
				Metadata: map[string]any{"auth_mode": mode, "access_token": "tok", "refresh_token": "rt-" + mode},
			}
			if !antigravityHasAICodeInferenceEntitlement(authBiz, cliproxyauth.AntigravityModelSelection{}, false) {
				t.Fatalf("expected auth_mode=%s to bypass consumer paidTier gate", mode)
			}
		}
	})

	t.Run("Finding10_QuotedNumericFinishReasonNormalizedEndToEnd", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-tok-fr","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"x"}]},"finishReason":"14"}]}`)),
			}, nil
		})
		exec := NewAntigravityExecutor(&config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		})
		auth := makePaidAuth("finding10-fr")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		resp, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
		if errExec != nil {
			t.Fatalf("Execute error = %v", errExec)
		}
		if got := ojson.GetBytesNoCopy(resp.Payload, "candidates.0.finishReason").String(); got != "UNEXPECTED_TOOL_CALL" {
			t.Fatalf("finishReason = %q, want UNEXPECTED_TOOL_CALL (payload=%s)", got, string(resp.Payload))
		}
	})

	t.Run("Finding11_XGoogUserProjectStrippedAfterCustomHeadersOnForbiddenTargets", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		cases := []struct {
			name        string
			mode        string
			authMode    string
			baseURL     string
			wantPresent bool
		}{
			{
				name:        "paygo_strips_custom_X_Goog_User_Project",
				mode:        config.AntigravityAICodeEndpointModeV1Alpha,
				authMode:    "business_agent_platform_paygo",
				baseURL:     "https://businessaicode.googleapis.com",
				wantPresent: false,
			},
			{
				name:        "enterprise_on_cloudcode_pa_strips_custom_X_Goog_User_Project",
				mode:        config.AntigravityAICodeEndpointModeV1Internal,
				authMode:    "business_licensed_enterprise",
				baseURL:     "https://daily-cloudcode-pa.googleapis.com.",
				wantPresent: false,
			},
			{
				name:        "enterprise_on_businessaicode_preserves_X_Goog_User_Project",
				mode:        config.AntigravityAICodeEndpointModeV1Alpha,
				authMode:    "business_licensed_enterprise",
				baseURL:     "https://businessaicode.googleapis.com",
				wantPresent: true,
			},
			{
				name:        "consumer_on_non_aicode_google_host_strips_custom_X_Goog_User_Project",
				mode:        config.AntigravityAICodeEndpointModeV1Internal,
				authMode:    "",
				baseURL:     "https://us-central1-aiplatform.googleapis.com.",
				wantPresent: false,
			},
			{
				name:        "consumer_on_configured_proxy_preserves_X_Goog_User_Project",
				mode:        config.AntigravityAICodeEndpointModeV1Internal,
				authMode:    "",
				baseURL:     "https://proxy.example.com",
				wantPresent: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var seenHeader string
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.String() == "https://oauth2.googleapis.com/token" {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-hdr-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
						}, nil
					}
					seenHeader = req.Header.Get("X-Goog-User-Project")
					body := `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`
					if strings.Contains(req.URL.Path, "/v1alpha:") {
						body = `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(body)),
					}, nil
				})

				exec := NewAntigravityExecutor(&config.Config{
					Antigravity: config.AntigravityConfig{AICodeEndpointMode: tc.mode},
				})
				auth := makePaidAuth("f11-" + tc.name)
				auth.Metadata["auth_mode"] = tc.authMode
				if tc.mode == config.AntigravityAICodeEndpointModeV1Alpha {
					auth.Attributes = map[string]string{
						"base_url":                   tc.baseURL,
						"header:X-Goog-User-Project": "custom-forced-proj",
						"quota_project":              "quota-proj-1",
					}
				} else {
					auth.Attributes = map[string]string{
						"base_url":                   tc.baseURL,
						"header:X-Goog-User-Project": "custom-forced-proj",
						"quota_project":              "quota-proj-1",
					}
				}

				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
				if _, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
					Model:   "gemini-2.5-flash",
					Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
				}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini}); errExec != nil {
					t.Fatalf("Execute(%s) error = %v", tc.name, errExec)
				}
				gotPresent := seenHeader != ""
				if gotPresent != tc.wantPresent {
					t.Fatalf("%s X-Goog-User-Project = %q (present=%v), want present=%v", tc.name, seenHeader, gotPresent, tc.wantPresent)
				}
			})
		}
	})

	t.Run("Finding13_InvalidGrantStopsWithoutFallbackOrScopeCooldown", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			body     string
			after401 bool
		}{
			{name: "zero_expires_in", body: `{"access_token":"tok-z","expires_in":0,"scope":"https://www.googleapis.com/auth/aicode"}`},
			{name: "empty_access_token", body: `{"access_token":"","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`},
			{name: "empty_after_401", after401: true, body: `{"access_token":"","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityAICodeCaches()
				t.Cleanup(resetAntigravityAICodeCaches)
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")

				var tokenCalls, inferenceCalls atomic.Int32
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					switch req.URL.String() {
					case "https://oauth2.googleapis.com/token":
						body := tc.body
						if tokenCalls.Add(1) == 1 && tc.after401 {
							body = `{"access_token":"initial-token","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`
						}
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(body)),
						}, nil
					default:
						inferenceCalls.Add(1)
						return &http.Response{
							StatusCode: http.StatusUnauthorized,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"status":"UNAUTHENTICATED","message":"Access token expired.","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`)),
						}, nil
					}
				})

				exec := NewAntigravityExecutor(&config.Config{
					Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
				})
				auth := makePaidAuth("f13-" + tc.name)
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

				_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
					Model:   "gemini-2.5-flash",
					Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
				}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
				var stop statusErr
				if !errors.Is(errExec, antigravity.ErrInvalidAICodeToken) || !errors.As(errExec, &stop) || stop.StatusCode() != http.StatusUnauthorized || !stop.IsRequestStop() || !stop.IsRequestScoped() {
					t.Fatalf("%s Execute error = %v, want request-scoped terminal 401", tc.name, errExec)
				}
				wantTokens, wantInference := int32(1), int32(0)
				if tc.after401 {
					wantTokens, wantInference = 2, 1
				}
				if tokenCalls.Load() != wantTokens || inferenceCalls.Load() != wantInference {
					t.Fatalf("%s calls token=%d inference=%d, want %d/%d", tc.name, tokenCalls.Load(), inferenceCalls.Load(), wantTokens, wantInference)
				}
				if exec.isInAICodeScopeCooldown(auth, antigravityNow()) {
					t.Fatalf("%s armed scope cooldown for an invalid grant", tc.name)
				}
			})
		}
	})

	t.Run("Round2_Finding1_HomeStrictSingleScopeAndInvalidPayloadArmShared1hCooldown", func(t *testing.T) {
		cases := []struct {
			name    string
			payload string
		}{
			{name: "missing_scope", payload: `{"access_token":"tok-1","expires_in":3600,"verified_grant_scope":"grant-r2-f1"}`},
			{name: "null_scope", payload: `{"access_token":"tok-1","expires_in":3600,"scope":null,"verified_grant_scope":"grant-r2-f1"}`},
			{name: "empty_scope", payload: `{"access_token":"tok-1","expires_in":3600,"scope":"","verified_grant_scope":"grant-r2-f1"}`},
			{name: "whitespace_scope", payload: `{"access_token":"tok-1","expires_in":3600,"scope":"   ","verified_grant_scope":"grant-r2-f1"}`},
			{name: "multi_scope", payload: `{"access_token":"tok-1","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode https://www.googleapis.com/auth/cloud-platform","verified_grant_scope":"grant-r2-f1"}`},
			{name: "empty_access_token", payload: `{"access_token":"","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode","verified_grant_scope":"grant-r2-f1"}`},
			{name: "zero_expires_in", payload: `{"access_token":"tok-1","expires_in":0,"scope":"https://www.googleapis.com/auth/aicode","verified_grant_scope":"grant-r2-f1"}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityAICodeCaches()
				origFetcher := antigravityHomeAICodeTokenFetcher
				origForceFetcher := antigravityHomeAICodeForceRefreshFetcher
				origNow := antigravityNow
				antigravityHomeAICodeTokenFetcher = nil
				antigravityHomeAICodeForceRefreshFetcher = nil
				baseTime := time.Date(2026, 11, 29, 15, 0, 0, 0, time.UTC)
				antigravityNow = func() time.Time { return baseTime }
				t.Cleanup(func() {
					antigravityHomeAICodeTokenFetcher = origFetcher
					antigravityHomeAICodeForceRefreshFetcher = origForceFetcher
					antigravityNow = origNow
					resetAntigravityAICodeCaches()
				})
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")

				var homeCalls atomic.Int32
				homeCfg := startAntigravityMockHomeRefreshServer(t, func(_, key string) []byte {
					if ojson.Get(key, "type").String() != "aicode-token" {
						return nil
					}
					homeCalls.Add(1)
					return []byte(tc.payload)
				})
				exec := NewAntigravityExecutor(&config.Config{
					Home:        homeCfg,
					Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
				})
				auth := &cliproxyauth.Auth{
					ID:                "home-strict-" + tc.name,
					Index:             "idx-strict-" + tc.name,
					Provider:          "antigravity",
					RegistrationEpoch: 1,
					Metadata: map[string]any{
						"access_token":                      "broad-tok",
						"project_id":                        "proj-home-strict",
						"expired":                           baseTime.Add(time.Hour).Format(time.RFC3339),
						"cpa_signature_cache_grant":         "grant-r2-f1",
						"cpa_signature_cache_grant_binding": "",
					},
				}
				auth.Metadata["cpa_signature_cache_grant_binding"] = antigravitySignatureGrantBinding(auth)

				tok1, err1 := exec.ensureAICodeAccessToken(context.Background(), auth)
				if tok1 != "" || !errors.Is(err1, errAICodeScopeMissing) {
					t.Fatalf("%s first ensureAICodeAccessToken = (%q, %v), want (empty, errAICodeScopeMissing)", tc.name, tok1, err1)
				}
				cacheKey := helps.AntigravityAICodeCacheKey(auth, "grant-r2-f1")
				if !helps.IsAntigravityAICodeScopeCooldown(cacheKey, baseTime.Add(59*time.Minute)) {
					t.Fatalf("%s expected shared 1h cooldown armed on key %q", tc.name, cacheKey)
				}
				if homeCalls.Load() != 1 {
					t.Fatalf("%s homeCalls after first call = %d, want 1", tc.name, homeCalls.Load())
				}
				// Subsequent call during cooldown must short-circuit without calling Home again.
				tok2, err2 := exec.ensureAICodeAccessToken(context.Background(), auth)
				if tok2 != "" || !errors.Is(err2, errAICodeScopeMissing) {
					t.Fatalf("%s second ensureAICodeAccessToken = (%q, %v), want (empty, errAICodeScopeMissing)", tc.name, tok2, err2)
				}
				if homeCalls.Load() != 1 {
					t.Fatalf("%s homeCalls during cooldown = %d, want 1", tc.name, homeCalls.Load())
				}
			})
		}
	})

	t.Run("Round2_Finding2_InFlightTokenExchangeGenerationGuardsAgainstConcurrentCooldown", func(t *testing.T) {
		for _, viaHome := range []bool{false, true} {
			modeName := "direct_oauth_token"
			if viaHome {
				modeName = "home_aicode_token"
			}
			t.Run(modeName, func(t *testing.T) {
				resetAntigravityAICodeCaches()
				origForceFetcher := antigravityHomeAICodeForceRefreshFetcher
				origNow := antigravityNow
				var clockMu sync.Mutex
				nowVal := time.Date(2026, 11, 29, 16, 0, 0, 0, time.UTC)
				antigravityNow = func() time.Time {
					clockMu.Lock()
					defer clockMu.Unlock()
					return nowVal
				}
				t.Cleanup(func() {
					antigravityHomeAICodeForceRefreshFetcher = origForceFetcher
					antigravityNow = origNow
					resetAntigravityAICodeCaches()
				})

				exchangeEntered := make(chan struct{})
				releaseExchange := make(chan struct{})

				exec := NewAntigravityExecutor(&config.Config{
					Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
				})
				var auth *cliproxyauth.Auth
				var cacheKey string
				ctx := context.Background()

				if viaHome {
					auth = &cliproxyauth.Auth{
						ID:                "r2-f2-home",
						Index:             "idx-r2-f2-home",
						Provider:          "antigravity",
						RegistrationEpoch: 1,
						Metadata: map[string]any{
							"access_token":                      "broad-home-tok",
							"expired":                           nowVal.Add(time.Hour).Format(time.RFC3339),
							"cpa_signature_cache_grant":         "grant-r2-f2-home",
							"cpa_signature_cache_grant_binding": "",
						},
					}
					auth.Metadata["cpa_signature_cache_grant_binding"] = antigravitySignatureGrantBinding(auth)
					cacheKey = helps.AntigravityAICodeCacheKey(auth, "grant-r2-f2-home")
					antigravityHomeAICodeForceRefreshFetcher = func(ctx context.Context, authIndex, grantScope, obsHash, rejHash string) (string, int, error) {
						close(exchangeEntered)
						<-releaseExchange
						return "stale-inflight-home-tok", 3600, nil
					}
				} else {
					auth = makePaidAuth("r2-f2-direct")
					cacheKey = helps.AntigravityAICodeCacheKey(auth, "")
					rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
						close(exchangeEntered)
						<-releaseExchange
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"stale-inflight-direct-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
						}, nil
					})
					ctx = context.WithValue(ctx, "cliproxy.roundtripper", http.RoundTripper(rt))
				}

				type mintResult struct {
					tok string
					err error
				}
				done := make(chan mintResult, 1)
				go func() {
					tok, errMint := exec.ensureAICodeAccessToken(ctx, auth)
					done <- mintResult{tok: tok, err: errMint}
				}()

				<-exchangeEntered
				// Concurrently activate shared 1h cooldown while exchange is blocked in flight.
				helps.MarkAntigravityAICodeScopeMissing(cacheKey, nowVal, antigravityAICodeScopeCooldownDuration)
				close(releaseExchange)

				got := <-done
				if got.tok != "" || !errors.Is(got.err, errAICodeScopeMissing) {
					t.Fatalf("%s ensureAICodeAccessToken = (%q, %v), want (empty, errAICodeScopeMissing)", modeName, got.tok, got.err)
				}
				if cached, ok := getFreshAICodeCachedToken(cacheKey, "", nowVal); ok {
					t.Fatalf("%s stale in-flight token leaked into cache: %q", modeName, cached)
				}
				if !helps.IsAntigravityAICodeScopeCooldown(cacheKey, nowVal.Add(30*time.Minute)) {
					t.Fatalf("%s expected shared 1h cooldown active", modeName)
				}
			})
		}
	})

	t.Run("Round2_Finding3_HTTP200InBandPermissionDeniedUsesWireStatus0AtAll3Sites", func(t *testing.T) {
		payloadCases := []struct {
			name          string
			inBandJSON    string
			wantFallback  bool
			wantErrStatus int
		}{
			{
				name:          "missing_code_permission_denied_never_falls_back",
				inBandJSON:    `{"error":{"status":"PERMISSION_DENIED","message":"ambiguous in-band"}}`,
				wantFallback:  false,
				wantErrStatus: http.StatusForbidden,
			},
			{
				name:          "code_500_permission_denied_never_falls_back",
				inBandJSON:    `{"error":{"code":500,"status":"PERMISSION_DENIED","message":"wrong code"}}`,
				wantFallback:  false,
				wantErrStatus: http.StatusInternalServerError,
			},
			{
				name:          "code_7_permission_denied_never_falls_back_on_http_200",
				inBandJSON:    `{"error":{"code":7,"status":"PERMISSION_DENIED","message":"route denied"}}`,
				wantFallback:  false,
				wantErrStatus: http.StatusForbidden,
			},
			{
				name:          "code_403_permission_denied_never_falls_back_on_http_200",
				inBandJSON:    `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"route denied"}}`,
				wantFallback:  false,
				wantErrStatus: http.StatusForbidden,
			},
		}
		for _, mode := range []string{"Execute_Gemini", "Execute_ClaudeNonStream", "ExecuteStream"} {
			for _, tc := range payloadCases {
				t.Run(mode+"/"+tc.name, func(t *testing.T) {
					resetAntigravityAICodeCaches()
					t.Cleanup(resetAntigravityAICodeCaches)
					t.Setenv("USE_AICODE", "")
					t.Setenv("AICODE_ENDPOINT_URL", "")

					var aicodeCalls, v1internalCalls atomic.Int32
					rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
						if req.URL.String() == "https://oauth2.googleapis.com/token" {
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     http.Header{"Content-Type": []string{"application/json"}},
								Body:       io.NopCloser(strings.NewReader(`{"access_token":"r2-f3-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
							}, nil
						}
						if strings.Contains(req.URL.Host, "aicode.googleapis.com") {
							aicodeCalls.Add(1)
							if mode == "Execute_Gemini" {
								return &http.Response{
									StatusCode: http.StatusOK,
									Header:     http.Header{"Content-Type": []string{"application/json"}},
									Body:       io.NopCloser(strings.NewReader(tc.inBandJSON)),
								}, nil
							}
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
								Body:       io.NopCloser(strings.NewReader("data: " + tc.inBandJSON + "\n\n")),
							}, nil
						}
						v1internalCalls.Add(1)
						if mode == "Execute_Gemini" {
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     http.Header{"Content-Type": []string{"application/json"}},
								Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"fallback-ok"}]},"finishReason":"STOP"}]}}`)),
							}, nil
						}
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
							Body:       io.NopCloser(strings.NewReader("data: " + `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"fallback-ok"}]},"finishReason":"STOP"}]}}` + "\n\n")),
						}, nil
					})

					exec := NewAntigravityExecutor(&config.Config{
						Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
					})
					auth := makePaidAuth("r2-f3-" + mode + "-" + tc.name)
					ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

					var execErr error
					switch mode {
					case "Execute_Gemini":
						_, execErr = exec.Execute(ctx, auth, cliproxyexecutor.Request{
							Model:   "gemini-2.5-flash",
							Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
						}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
					case "Execute_ClaudeNonStream":
						_, execErr = exec.Execute(ctx, auth, cliproxyexecutor.Request{
							Model:   "claude-sonnet-4-6",
							Payload: []byte(`{"model":"claude-sonnet-4-6","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`),
						}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, ResponseFormat: sdktranslator.FormatClaude})
					case "ExecuteStream":
						resStream, errOpen := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
							Model:   "gemini-2.5-flash",
							Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
						}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini, Stream: true})
						if errOpen != nil {
							execErr = errOpen
						} else {
							for chunk := range resStream.Chunks {
								if chunk.Err != nil {
									execErr = chunk.Err
								}
							}
						}
					}

					if tc.wantFallback {
						if execErr != nil {
							t.Fatalf("%s/%s unexpected error: %v", mode, tc.name, execErr)
						}
						if aicodeCalls.Load() != 1 || v1internalCalls.Load() != 1 {
							t.Fatalf("%s/%s calls aicode=%d v1internal=%d, want 1/1", mode, tc.name, aicodeCalls.Load(), v1internalCalls.Load())
						}
					} else {
						if execErr == nil {
							t.Fatalf("%s/%s expected error without fallback, got nil", mode, tc.name)
						}
						if v1internalCalls.Load() != 0 {
							t.Fatalf("%s/%s unexpectedly fell back to v1internal (%d calls)", mode, tc.name, v1internalCalls.Load())
						}
						if gotStatus := antigravityStatusCodeFromError(execErr); gotStatus != tc.wantErrStatus {
							t.Fatalf("%s/%s outward error status = %d, want %d (err=%v)", mode, tc.name, gotStatus, tc.wantErrStatus, execErr)
						}
					}
				})
			}
		}
	})

	t.Run("Round2_Finding4_All7HardBillingCodesBeatLocationNotEligibleInBothOrderings", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		exec := NewAntigravityExecutor(&config.Config{})
		hardBillingCodes := []string{
			"MONETIZATION_DENIED",
			"USER_SPEND_CAP_EXCEEDED",
			"PREPAID_BALANCE_EXHAUSTED",
			"PROJECT_SPEND_CAP_EXHAUSTED",
			"INSUFFICIENT_G1_CREDITS_BALANCE",
			"BILLING_ACCOUNT_SPEND_LIMIT_EXHAUSTED",
			"GEMINI_ENTERPRISE_USER_QUOTA_EXHAUSTED",
		}
		for _, code := range hardBillingCodes {
			for _, locationFirst := range []bool{false, true} {
				auth := makePaidAuth("r2-f4-" + code)
				var details string
				if locationFirst {
					details = `[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + code + `"}]`
				} else {
					details = `[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + code + `"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]`
				}
				body := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"denied","details":` + details + `}}`)
				if reason, okFB := exec.shouldFallbackAICodeToV1Internal(auth, http.StatusForbidden, http.StatusForbidden, body); okFB {
					t.Fatalf("code=%s locationFirst=%v unexpectedly fell back with reason=%q", code, locationFirst, reason)
				}
				if exec.isAICodeLocationBlocked(auth) {
					t.Fatalf("code=%s locationFirst=%v unexpectedly marked location blocked", code, locationFirst)
				}
			}
		}
	})

	t.Run("Round2_Finding7_CountTokensLoadCodeAssistAndHttpRequestStripCustomXGoogUserProjectAfterAttrs", func(t *testing.T) {
		// 1. Verify IsNonAICodeGoogleHost and ShouldOmitAntigravityUserProjectHeader agree 100% on businessaicode.
		if !antigravity.IsNonAICodeGoogleHost("https://businessaicode.googleapis.com/v1alpha:generateContent") {
			t.Fatal("IsNonAICodeGoogleHost(businessaicode) = false, want true")
		}
		if !antigravity.ShouldOmitAntigravityUserProjectHeader("", "https://businessaicode.googleapis.com/v1alpha:generateContent") {
			t.Fatal("ShouldOmitAntigravityUserProjectHeader(empty, businessaicode) = false, want true")
		}
		if !antigravity.ShouldOmitAntigravityUserProjectHeader("personal_consumer", "https://businessaicode.googleapis.com/v1alpha:generateContent") {
			t.Fatal("ShouldOmitAntigravityUserProjectHeader(personal_consumer, businessaicode) = false, want true")
		}
		if !antigravity.ShouldOmitAntigravityUserProjectHeader("business_agent_platform_paygo", "https://businessaicode.googleapis.com/v1alpha:generateContent") {
			t.Fatal("ShouldOmitAntigravityUserProjectHeader(paygo, businessaicode) = false, want true")
		}
		if antigravity.ShouldOmitAntigravityUserProjectHeader("business_licensed_enterprise", "https://businessaicode.googleapis.com/v1alpha:generateContent") {
			t.Fatal("ShouldOmitAntigravityUserProjectHeader(enterprise, businessaicode) = true, want false")
		}

		// 2. CountTokens strips custom header:X-Goog-User-Project per Hub 2.36.0 rules.
		// Note: CountTokens always targets v1internal, so a businessaicode base_url falls back to
		// daily-cloudcode-pa.googleapis.com and therefore also omits X-Goog-User-Project.
		countTokensCases := []struct {
			name        string
			authMode    string
			baseURL     string
			wantHost    string
			wantPresent bool
		}{
			{name: "paygo_on_cloudcode_pa", authMode: "business_agent_platform_paygo", baseURL: "https://daily-cloudcode-pa.googleapis.com", wantHost: "daily-cloudcode-pa.googleapis.com", wantPresent: false},
			{name: "enterprise_on_cloudcode_pa", authMode: "business_licensed_enterprise", baseURL: "https://daily-cloudcode-pa.googleapis.com", wantHost: "daily-cloudcode-pa.googleapis.com", wantPresent: false},
			{name: "consumer_on_cloudcode_pa", authMode: "personal_consumer", baseURL: "https://daily-cloudcode-pa.googleapis.com", wantHost: "daily-cloudcode-pa.googleapis.com", wantPresent: false},
			{name: "consumer_on_businessaicode", authMode: "personal_consumer", baseURL: "https://businessaicode.googleapis.com", wantHost: "daily-cloudcode-pa.googleapis.com", wantPresent: false},
			{name: "enterprise_on_businessaicode_ccpa_fallback", authMode: "business_licensed_enterprise", baseURL: "https://businessaicode.googleapis.com", wantHost: "daily-cloudcode-pa.googleapis.com", wantPresent: false},
			{name: "enterprise_on_custom_proxy", authMode: "business_licensed_enterprise", baseURL: "https://proxy.example.com", wantHost: "proxy.example.com", wantPresent: true},
			{name: "consumer_on_custom_proxy", authMode: "personal_consumer", baseURL: "https://proxy.example.com", wantHost: "proxy.example.com", wantPresent: true},
		}
		for _, tc := range countTokensCases {
			t.Run("CountTokens/"+tc.name, func(t *testing.T) {
				var seenHeader string
				var seenHost string
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					seenHeader = req.Header.Get("X-Goog-User-Project")
					seenHost = req.URL.Host
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"totalTokens":42}`)),
					}, nil
				})
				exec := NewAntigravityExecutor(&config.Config{})
				auth := makePaidAuth("r2-f7-ct-" + tc.name)
				auth.Attributes = map[string]string{
					"base_url":                   tc.baseURL,
					"auth_mode":                  tc.authMode,
					"header:X-Goog-User-Project": "custom-forced-proj",
				}
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
				if _, errCT := exec.CountTokens(ctx, auth, cliproxyexecutor.Request{
					Model:   "gemini-2.5-flash",
					Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
				}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini}); errCT != nil {
					t.Fatalf("CountTokens(%s) error = %v", tc.name, errCT)
				}
				if seenHost != tc.wantHost {
					t.Fatalf("CountTokens(%s) host = %q, want %q", tc.name, seenHost, tc.wantHost)
				}
				if gotPresent := seenHeader != ""; gotPresent != tc.wantPresent {
					t.Fatalf("CountTokens(%s) X-Goog-User-Project = %q (present=%v), want present=%v", tc.name, seenHeader, gotPresent, tc.wantPresent)
				}
			})
		}

		// 3. loadCodeAssist (updateAntigravityCreditsBalance) strips custom header:X-Goog-User-Project on cloudcode-pa.
		for _, authMode := range []string{"business_agent_platform_paygo", "business_licensed_enterprise", "personal_consumer"} {
			t.Run("loadCodeAssist/"+authMode, func(t *testing.T) {
				var seenHeader string
				var loadCalls atomic.Int32
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					loadCalls.Add(1)
					seenHeader = req.Header.Get("X-Goog-User-Project")
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"100"}]}}`)),
					}, nil
				})
				exec := NewAntigravityExecutor(&config.Config{
					QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
				})
				auth := makePaidAuth("r2-f7-lca-" + authMode)
				auth.Attributes = map[string]string{
					"auth_mode":                  authMode,
					"header:X-Goog-User-Project": "custom-forced-proj",
				}
				t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
				exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")
				if loadCalls.Load() != 1 {
					t.Fatalf("loadCodeAssist(%s) calls = %d, want 1", authMode, loadCalls.Load())
				}
				if seenHeader != "" {
					t.Fatalf("loadCodeAssist(%s) X-Goog-User-Project = %q, want empty", authMode, seenHeader)
				}
			})
		}

		// 4. HttpRequest strips custom header:X-Goog-User-Project on omitted hosts/modes.
		for _, tc := range []struct {
			name        string
			authMode    string
			targetURL   string
			wantPresent bool
		}{
			{name: "paygo_on_businessaicode", authMode: "business_agent_platform_paygo", targetURL: "https://businessaicode.googleapis.com/v1alpha:generateContent", wantPresent: false},
			{name: "consumer_on_businessaicode", authMode: "personal_consumer", targetURL: "https://businessaicode.googleapis.com/v1alpha:generateContent", wantPresent: false},
			{name: "enterprise_on_cloudcode_pa", authMode: "business_licensed_enterprise", targetURL: "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent", wantPresent: false},
			{name: "enterprise_on_businessaicode", authMode: "business_licensed_enterprise", targetURL: "https://businessaicode.googleapis.com/v1alpha:generateContent", wantPresent: true},
		} {
			t.Run("HttpRequest/"+tc.name, func(t *testing.T) {
				var seenHeader string
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					seenHeader = req.Header.Get("X-Goog-User-Project")
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
					}, nil
				})
				exec := NewAntigravityExecutor(&config.Config{})
				auth := makePaidAuth("r2-f7-http-" + tc.name)
				auth.Attributes = map[string]string{
					"auth_mode":                  tc.authMode,
					"header:X-Goog-User-Project": "custom-forced-proj",
				}
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
				httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodPost, tc.targetURL, bytes.NewReader([]byte("{}")))
				if errReq != nil {
					t.Fatalf("NewRequest error: %v", errReq)
				}
				resp, errDo := exec.HttpRequest(ctx, auth, httpReq)
				if errDo != nil {
					t.Fatalf("HttpRequest(%s) error = %v", tc.name, errDo)
				}
				if resp != nil && resp.Body != nil {
					_ = resp.Body.Close()
				}
				if gotPresent := seenHeader != ""; gotPresent != tc.wantPresent {
					t.Fatalf("HttpRequest(%s) X-Goog-User-Project = %q (present=%v), want present=%v", tc.name, seenHeader, gotPresent, tc.wantPresent)
				}
			})
		}
	})

	t.Run("Round3_Finding3_HTTP200InBand500InternalMentioningScopeNeverFallsBackOrCoolsDown", func(t *testing.T) {
		payloadCases := []struct {
			name           string
			inBandJSON     string
			wantFallback   bool
			wantErrStatus  int
			wantScopeCool  bool
			wantLocBlocked bool
		}{
			{
				name:          "500_internal_mentioning_scope_never_falls_back",
				inBandJSON:    `{"error":{"code":500,"status":"INTERNAL","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
				wantFallback:  false,
				wantErrStatus: http.StatusInternalServerError,
			},
			{
				name:          "500_internal_with_location_error_info_never_falls_back",
				inBandJSON:    `{"error":{"code":500,"status":"INTERNAL","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]}}`,
				wantFallback:  false,
				wantErrStatus: http.StatusInternalServerError,
			},
			{
				name:          "403_permission_denied_scope_still_falls_back_and_cools_down",
				inBandJSON:    `{"error":{"code":7,"status":"PERMISSION_DENIED","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
				wantFallback:  true,
				wantScopeCool: true,
			},
		}
		for _, mode := range []string{"Execute_Gemini", "Execute_ClaudeNonStream", "ExecuteStream"} {
			for _, tc := range payloadCases {
				t.Run(mode+"/"+tc.name, func(t *testing.T) {
					resetAntigravityAICodeCaches()
					t.Cleanup(resetAntigravityAICodeCaches)
					t.Setenv("USE_AICODE", "")
					t.Setenv("AICODE_ENDPOINT_URL", "")

					var aicodeCalls, v1internalCalls atomic.Int32
					rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
						if req.URL.String() == "https://oauth2.googleapis.com/token" {
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     http.Header{"Content-Type": []string{"application/json"}},
								Body:       io.NopCloser(strings.NewReader(`{"access_token":"r3-f3-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
							}, nil
						}
						if strings.Contains(req.URL.Host, "aicode.googleapis.com") {
							aicodeCalls.Add(1)
							if mode == "Execute_Gemini" {
								return &http.Response{
									StatusCode: http.StatusOK,
									Header:     http.Header{"Content-Type": []string{"application/json"}},
									Body:       io.NopCloser(strings.NewReader(tc.inBandJSON)),
								}, nil
							}
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
								Body:       io.NopCloser(strings.NewReader("data: " + tc.inBandJSON + "\n\n")),
							}, nil
						}
						v1internalCalls.Add(1)
						if mode == "Execute_Gemini" {
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     http.Header{"Content-Type": []string{"application/json"}},
								Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"fallback-ok"}]},"finishReason":"STOP"}]}}`)),
							}, nil
						}
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
							Body:       io.NopCloser(strings.NewReader("data: " + `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"fallback-ok"}]},"finishReason":"STOP"}]}}` + "\n\n")),
						}, nil
					})

					exec := NewAntigravityExecutor(&config.Config{
						Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
					})
					auth := makePaidAuth("r3-f3-" + mode + "-" + tc.name)
					ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

					var execErr error
					switch mode {
					case "Execute_Gemini":
						_, execErr = exec.Execute(ctx, auth, cliproxyexecutor.Request{
							Model:   "gemini-2.5-flash",
							Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
						}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
					case "Execute_ClaudeNonStream":
						_, execErr = exec.Execute(ctx, auth, cliproxyexecutor.Request{
							Model:   "claude-sonnet-4-6",
							Payload: []byte(`{"model":"claude-sonnet-4-6","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`),
						}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, ResponseFormat: sdktranslator.FormatClaude})
					case "ExecuteStream":
						resStream, errOpen := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
							Model:   "gemini-2.5-flash",
							Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
						}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini, Stream: true})
						if errOpen != nil {
							execErr = errOpen
						} else {
							for chunk := range resStream.Chunks {
								if chunk.Err != nil {
									execErr = chunk.Err
								}
							}
						}
					}

					if tc.wantFallback {
						if execErr != nil {
							t.Fatalf("%s/%s unexpected error: %v", mode, tc.name, execErr)
						}
						if aicodeCalls.Load() != 1 || v1internalCalls.Load() != 1 {
							t.Fatalf("%s/%s calls aicode=%d v1internal=%d, want 1/1", mode, tc.name, aicodeCalls.Load(), v1internalCalls.Load())
						}
					} else {
						if execErr == nil {
							t.Fatalf("%s/%s expected error without fallback, got nil", mode, tc.name)
						}
						if v1internalCalls.Load() != 0 {
							t.Fatalf("%s/%s unexpectedly fell back to v1internal (%d calls)", mode, tc.name, v1internalCalls.Load())
						}
						if gotStatus := antigravityStatusCodeFromError(execErr); gotStatus != tc.wantErrStatus {
							t.Fatalf("%s/%s outward error status = %d, want %d (err=%v)", mode, tc.name, gotStatus, tc.wantErrStatus, execErr)
						}
					}
					if gotScope := exec.isInAICodeScopeCooldown(auth, antigravityNow()); gotScope != tc.wantScopeCool {
						t.Fatalf("%s/%s scope cooldown = %v, want %v", mode, tc.name, gotScope, tc.wantScopeCool)
					}
					if gotLoc := exec.isAICodeLocationBlocked(auth); gotLoc != tc.wantLocBlocked {
						t.Fatalf("%s/%s location blocked = %v, want %v", mode, tc.name, gotLoc, tc.wantLocBlocked)
					}
				})
			}
		}
	})

	t.Run("Round3_Finding4_InFlightExchangeGuardSurvives9000KeyLRUChurn", func(t *testing.T) {
		for _, viaHome := range []bool{false, true} {
			modeName := "direct_oauth_token"
			if viaHome {
				modeName = "home_aicode_token"
			}
			t.Run(modeName, func(t *testing.T) {
				resetAntigravityAICodeCaches()
				origForceFetcher := antigravityHomeAICodeForceRefreshFetcher
				origNow := antigravityNow
				nowVal := time.Date(2026, 11, 29, 17, 0, 0, 0, time.UTC)
				antigravityNow = func() time.Time { return nowVal }
				t.Cleanup(func() {
					antigravityHomeAICodeForceRefreshFetcher = origForceFetcher
					antigravityNow = origNow
					resetAntigravityAICodeCaches()
				})

				exchangeEntered := make(chan struct{})
				releaseExchange := make(chan struct{})

				exec := NewAntigravityExecutor(&config.Config{
					Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
				})
				var auth *cliproxyauth.Auth
				var cacheKey string
				ctx := context.Background()

				if viaHome {
					auth = &cliproxyauth.Auth{
						ID:                "r3-f4-home",
						Index:             "idx-r3-f4-home",
						Provider:          "antigravity",
						RegistrationEpoch: 1,
						Metadata: map[string]any{
							"access_token":                      "broad-home-r3-f4",
							"expired":                           nowVal.Add(time.Hour).Format(time.RFC3339),
							"cpa_signature_cache_grant":         "grant-r3-f4-home",
							"cpa_signature_cache_grant_binding": "",
						},
					}
					auth.Metadata["cpa_signature_cache_grant_binding"] = antigravitySignatureGrantBinding(auth)
					cacheKey = helps.AntigravityAICodeCacheKey(auth, "grant-r3-f4-home")
					antigravityHomeAICodeForceRefreshFetcher = func(ctx context.Context, authIndex, grantScope, obsHash, rejHash string) (string, int, error) {
						close(exchangeEntered)
						<-releaseExchange
						return "stale-churned-home-tok", 3600, nil
					}
				} else {
					auth = makePaidAuth("r3-f4-direct")
					cacheKey = helps.AntigravityAICodeCacheKey(auth, "")
					rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
						close(exchangeEntered)
						<-releaseExchange
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"stale-churned-direct-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
						}, nil
					})
					ctx = context.WithValue(ctx, "cliproxy.roundtripper", http.RoundTripper(rt))
				}

				type mintResult struct {
					tok string
					err error
				}
				done := make(chan mintResult, 1)
				go func() {
					tok, errMint := exec.ensureAICodeAccessToken(ctx, auth)
					done <- mintResult{tok: tok, err: errMint}
				}()

				<-exchangeEntered
				// Activate cooldown for cacheKey, then churn 9000 unrelated keys to evict cacheKey from LRU.
				helps.MarkAntigravityAICodeScopeMissing(cacheKey, nowVal, antigravityAICodeScopeCooldownDuration)
				for i := 0; i < 9000; i++ {
					helps.MarkAntigravityAICodeScopeMissing(fmt.Sprintf("r3-f4-churn-%d", i), nowVal, antigravityAICodeScopeCooldownDuration)
				}
				if helps.IsAntigravityAICodeScopeCooldown(cacheKey, nowVal.Add(time.Minute)) {
					t.Fatalf("%s expected 9000-key churn to evict cacheKey from bounded LRU", modeName)
				}
				close(releaseExchange)

				got := <-done
				if got.tok != "" || !errors.Is(got.err, errAICodeScopeMissing) {
					t.Fatalf("%s ensureAICodeAccessToken after 9000-key churn = (%q, %v), want (empty, errAICodeScopeMissing)", modeName, got.tok, got.err)
				}
				if cached, ok := getFreshAICodeCachedToken(cacheKey, "", nowVal); ok {
					t.Fatalf("%s stale churned token leaked into cache: %q", modeName, cached)
				}
			})
		}
	})

	t.Run("Round3_Finding5_Redirect307FromCustomProxyToGoogleHostStripsXGoogUserProject", func(t *testing.T) {
		// 1. CountTokens: custom proxy (keeps header) -> 307 redirect to daily-cloudcode-pa (must strip header).
		t.Run("CountTokens_307", func(t *testing.T) {
			var hop1Hdr, hop2Hdr string
			var hops atomic.Int32
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				hop := hops.Add(1)
				if hop == 1 {
					hop1Hdr = req.Header.Get("X-Goog-User-Project")
					return &http.Response{
						StatusCode: http.StatusTemporaryRedirect,
						Header:     http.Header{"Location": []string{"https://daily-cloudcode-pa.googleapis.com/v1internal:countTokens"}},
						Body:       io.NopCloser(strings.NewReader("")),
					}, nil
				}
				hop2Hdr = req.Header.Get("X-Goog-User-Project")
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"totalTokens":42}`)),
				}, nil
			})
			exec := NewAntigravityExecutor(&config.Config{})
			auth := makePaidAuth("r3-f5-ct-307")
			auth.Attributes = map[string]string{
				"base_url":                   "https://proxy.example.com",
				"auth_mode":                  "personal_consumer",
				"header:X-Goog-User-Project": "custom-forced-proj",
			}
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
			if _, errCT := exec.CountTokens(ctx, auth, cliproxyexecutor.Request{
				Model:   "gemini-2.5-flash",
				Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
			}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini}); errCT != nil {
				t.Fatalf("CountTokens 307 redirect error = %v", errCT)
			}
			if hops.Load() != 2 || hop1Hdr != "custom-forced-proj" || hop2Hdr != "" {
				t.Fatalf("CountTokens 307 hops=%d hop1=%q hop2=%q, want hops=2 hop1=custom-forced-proj hop2=empty", hops.Load(), hop1Hdr, hop2Hdr)
			}
		})

		// 2. loadCodeAssist: custom proxy -> 307 redirect to daily-cloudcode-pa (must strip header).
		t.Run("loadCodeAssist_307", func(t *testing.T) {
			var hop1Hdr, hop2Hdr string
			var hops atomic.Int32
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				hop := hops.Add(1)
				if hop == 1 {
					hop1Hdr = req.Header.Get("X-Goog-User-Project")
					return &http.Response{
						StatusCode: http.StatusTemporaryRedirect,
						Header:     http.Header{"Location": []string{"https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist"}},
						Body:       io.NopCloser(strings.NewReader("")),
					}, nil
				}
				hop2Hdr = req.Header.Get("X-Goog-User-Project")
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"paidTier":{"id":"g1-pro-tier","availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"100"}]}}`)),
				}, nil
			})
			exec := NewAntigravityExecutor(&config.Config{
				QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			})
			auth := makePaidAuth("r3-f5-lca-307")
			auth.Attributes = map[string]string{
				"base_url":                   "https://proxy.example.com",
				"auth_mode":                  "personal_consumer",
				"header:X-Goog-User-Project": "custom-forced-proj",
			}
			t.Cleanup(func() { cliproxyauth.SetAntigravityCreditsHintForAuth(auth, cliproxyauth.AntigravityCreditsHint{}) })
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
			exec.updateAntigravityCreditsBalance(ctx, auth, "broad-tok")
			if hops.Load() != 2 || hop1Hdr != "custom-forced-proj" || hop2Hdr != "" {
				t.Fatalf("loadCodeAssist 307 hops=%d hop1=%q hop2=%q, want hops=2 hop1=custom-forced-proj hop2=empty", hops.Load(), hop1Hdr, hop2Hdr)
			}
		})

		// 3. HttpRequest: enterprise businessaicode with header:X-Goog-User-Project -> 307 redirect to cloudcode-pa.
		t.Run("HttpRequest_307", func(t *testing.T) {
			var hop1Hdr, hop2Hdr string
			var hops atomic.Int32
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				hop := hops.Add(1)
				if hop == 1 {
					hop1Hdr = req.Header.Get("X-Goog-User-Project")
					return &http.Response{
						StatusCode: http.StatusTemporaryRedirect,
						Header:     http.Header{"Location": []string{"https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent"}},
						Body:       io.NopCloser(strings.NewReader("")),
					}, nil
				}
				hop2Hdr = req.Header.Get("X-Goog-User-Project")
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
				}, nil
			})
			exec := NewAntigravityExecutor(&config.Config{})
			auth := makePaidAuth("r3-f5-http-307")
			auth.Attributes = map[string]string{
				"auth_mode":                  "business_licensed_enterprise",
				"header:X-Goog-User-Project": "custom-forced-proj",
			}
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
			httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodPost, "https://businessaicode.googleapis.com/v1alpha:generateContent", bytes.NewReader([]byte("{}")))
			if errReq != nil {
				t.Fatalf("NewRequest error: %v", errReq)
			}
			resp, errDo := exec.HttpRequest(ctx, auth, httpReq)
			if errDo != nil {
				t.Fatalf("HttpRequest 307 error = %v", errDo)
			}
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			if hops.Load() != 2 || hop1Hdr != "custom-forced-proj" || hop2Hdr != "" {
				t.Fatalf("HttpRequest 307 hops=%d hop1=%q hop2=%q, want hops=2 hop1=custom-forced-proj hop2=empty", hops.Load(), hop1Hdr, hop2Hdr)
			}
		})

		// 4. Execute: custom proxy -> 307 redirect to daily-cloudcode-pa (must strip header).
		t.Run("Execute_307", func(t *testing.T) {
			resetAntigravityAICodeCaches()
			t.Cleanup(resetAntigravityAICodeCaches)
			var hop1Hdr, hop2Hdr string
			var hops atomic.Int32
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				hop := hops.Add(1)
				if hop == 1 {
					hop1Hdr = req.Header.Get("X-Goog-User-Project")
					return &http.Response{
						StatusCode: http.StatusTemporaryRedirect,
						Header:     http.Header{"Location": []string{"https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent"}},
						Body:       io.NopCloser(strings.NewReader("")),
					}, nil
				}
				hop2Hdr = req.Header.Get("X-Goog-User-Project")
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`)),
				}, nil
			})
			exec := NewAntigravityExecutor(&config.Config{
				Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal},
			})
			auth := makePaidAuth("r3-f5-exec-307")
			auth.Attributes = map[string]string{
				"base_url":                   "https://proxy.example.com",
				"auth_mode":                  "personal_consumer",
				"header:X-Goog-User-Project": "custom-forced-proj",
			}
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
			if _, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
				Model:   "gemini-2.5-flash",
				Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
			}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini}); errExec != nil {
				t.Fatalf("Execute 307 error = %v", errExec)
			}
			if hops.Load() != 2 || hop1Hdr != "custom-forced-proj" || hop2Hdr != "" {
				t.Fatalf("Execute 307 hops=%d hop1=%q hop2=%q, want hops=2 hop1=custom-forced-proj hop2=empty", hops.Load(), hop1Hdr, hop2Hdr)
			}
		})
	})
}
