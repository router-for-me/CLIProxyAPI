package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestIssue9029_AntigravityExecutor403ValidationContinueAndCooldownFailover(t *testing.T) {
	const validation403Body = `{"error":{"code":403,"message":"Verify your account to continue.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED","domain":"cloudcode-pa.googleapis.com"}]}}`
	const successBody = `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"verified-ok"}]},"finishReason":"STOP"}]}}`
	reqPayload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)

	for _, stream := range []bool{false, true} {
		mode := "execute"
		if stream {
			mode = "stream"
		}
		t.Run(mode, func(t *testing.T) {
			resetAntigravityCreditsRetryState()
			t.Cleanup(resetAntigravityCreditsRetryState)

			var mu sync.Mutex
			var tokensSeen []string
			rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				if r.Body != nil {
					_, _ = io.ReadAll(r.Body)
				}
				token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				mu.Lock()
				tokensSeen = append(tokensSeen, token)
				mu.Unlock()
				if token == "tok-unverified-1" || token == "tok-unverified-2" {
					return &http.Response{
						StatusCode: http.StatusForbidden,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(validation403Body)),
					}, nil
				}
				if stream {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader("data: " + successBody + "\n\n")),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(successBody)),
				}, nil
			})

			cfg := &config.Config{
				OAuthRequestScopedErrors: map[string][]config.RequestScopedErrorRule{
					"antigravity": {
						{
							Status: http.StatusForbidden,
							Match:  []string{"VALIDATION_REQUIRED", "Verify your account to continue"},
							Action: cliproxyauth.RequestScopedActionContinueAndCooldown,
						},
					},
				},
			}
			exec := NewAntigravityExecutor(cfg)
			manager := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
			manager.SetConfig(cfg)
			manager.SetRoundTripperProvider(issue7751StaticRTProvider{rt: rt})
			manager.SetRetryConfig(0, 0, 0)
			manager.RegisterExecutor(exec)

			model := "gemini-4-argon-issue9029-" + mode
			auth1 := newIssue7882Auth("issue9029-unverified-1-"+mode, "https://example.invalid")
			auth1.Metadata["access_token"] = "tok-unverified-1"
			auth1.Attributes = map[string]string{
				cliproxyauth.AttributeAuthKind: cliproxyauth.AuthKindOAuth,
				"priority":                     "100",
			}
			auth2 := newIssue7882Auth("issue9029-unverified-2-"+mode, "https://example.invalid")
			auth2.Metadata["access_token"] = "tok-unverified-2"
			auth2.Attributes = map[string]string{
				cliproxyauth.AttributeAuthKind: cliproxyauth.AuthKindOAuth,
				"priority":                     "90",
			}
			auth3 := newIssue7882Auth("issue9029-verified-3-"+mode, "https://example.invalid")
			auth3.Metadata["access_token"] = "tok-verified-3"
			auth3.Attributes = map[string]string{
				cliproxyauth.AttributeAuthKind: cliproxyauth.AuthKindOAuth,
				"priority":                     "10",
			}

			reg := registry.GetGlobalRegistry()
			for _, a := range []*cliproxyauth.Auth{auth1, auth2, auth3} {
				a.Status = cliproxyauth.StatusActive
				reg.RegisterClient(a.ID, "antigravity", []*registry.ModelInfo{{ID: model}})
				id := a.ID
				authRef := a
				t.Cleanup(func() {
					reg.UnregisterClient(id)
					closeAntigravityAuthIdleTransports(authRef)
				})
				if _, errReg := manager.Register(context.Background(), a); errReg != nil {
					t.Fatalf("Register(%s) error = %v", a.ID, errReg)
				}
			}

			ctx := cliproxyauth.WithSkipPersist(context.Background())
			opts := cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatAntigravity,
				ResponseFormat: sdktranslator.FormatAntigravity,
				Stream:         stream,
			}

			var payload []byte
			var errRun error
			if stream {
				var res *cliproxyexecutor.StreamResult
				res, errRun = manager.ExecuteStream(ctx, []string{"antigravity"}, cliproxyexecutor.Request{Model: model, Payload: reqPayload}, opts)
				if errRun == nil {
					for chunk := range res.Chunks {
						if chunk.Err != nil {
							errRun = chunk.Err
							break
						}
						payload = append(payload, chunk.Payload...)
					}
				}
			} else {
				var resp cliproxyexecutor.Response
				resp, errRun = manager.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{Model: model, Payload: reqPayload}, opts)
				payload = resp.Payload
			}
			if errRun != nil {
				t.Fatalf("%s error = %v, want nil (failover to verified credential)", mode, errRun)
			}
			if !strings.Contains(string(payload), "verified-ok") {
				t.Fatalf("%s payload = %q, want verified-ok", mode, string(payload))
			}

			mu.Lock()
			gotTokens := append([]string(nil), tokensSeen...)
			mu.Unlock()
			if len(gotTokens) != 3 || gotTokens[0] != "tok-unverified-1" || gotTokens[1] != "tok-unverified-2" || gotTokens[2] != "tok-verified-3" {
				t.Fatalf("%s upstream tokens = %v, want [tok-unverified-1 tok-unverified-2 tok-verified-3]", mode, gotTokens)
			}

			for _, id := range []string{auth1.ID, auth2.ID} {
				snap, ok := manager.GetByID(id)
				if !ok || snap == nil {
					t.Fatalf("auth %s missing", id)
				}
				if !snap.NextRetryAfter.After(time.Now()) {
					t.Fatalf("auth %s expected cooldown after 403 VALIDATION_REQUIRED continue-and-cooldown, got nextRetry=%v", id, snap.NextRetryAfter)
				}
			}
		})
	}
}

func TestIssue9029_AntigravityOAuthPrepareValidationRequiredContinueFailover(t *testing.T) {
	// Upstream OAuth 403 carries VALIDATION_REQUIRED only in error.details[].reason,
	// while the message contains a redacted secret and none of the English fallback phrases.
	const oauthValidationOnlyInDetailsBody = `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Verify account ya29.a0AfB_issue9029Secret","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]},"refresh_token":"opaque-issue9029-refresh-secret"}`
	const oauthMixedPolicyBody = `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"VALIDATION_REQUIRED: Verify account ya29.a0AfB_issue9029Mixed","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED"}]}}`
	const oauthMixedUntypedPolicyBody = `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"VALIDATION_REQUIRED: Verify account ya29.a0AfB_issue9029MixedUntyped","details":[{"reason":"VALIDATION_REQUIRED"},{"reason":"AI_POLICY_REQUIRED"}]}}`
	const successBody = `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"oauth-prepare-failover-ok"}]},"finishReason":"STOP"}]}}`
	reqPayload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)

	for _, stream := range []bool{false, true} {
		mode := "execute"
		if stream {
			mode = "stream"
		}
		t.Run("validation_required_fails_over/"+mode, func(t *testing.T) {
			resetAntigravityCreditsRetryState()
			t.Cleanup(resetAntigravityCreditsRetryState)

			var mu sync.Mutex
			var oauthHits int
			var inferTokens []string
			rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				if r.Body != nil {
					_, _ = io.ReadAll(r.Body)
				}
				if strings.Contains(r.URL.Host, "oauth2.googleapis.com") {
					mu.Lock()
					oauthHits++
					mu.Unlock()
					return &http.Response{
						StatusCode: http.StatusForbidden,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(oauthValidationOnlyInDetailsBody)),
					}, nil
				}
				token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				mu.Lock()
				inferTokens = append(inferTokens, token)
				mu.Unlock()
				if stream {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader("data: " + successBody + "\n\n")),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(successBody)),
				}, nil
			})

			cfg := &config.Config{
				OAuthRequestScopedErrors: map[string][]config.RequestScopedErrorRule{
					"antigravity": {
						{
							Status: http.StatusForbidden,
							Match:  []string{"VALIDATION_REQUIRED"},
							Action: cliproxyauth.RequestScopedActionContinueAndCooldown,
						},
					},
				},
			}
			exec := NewAntigravityExecutor(cfg)
			manager := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
			manager.SetConfig(cfg)
			manager.SetRoundTripperProvider(issue7751StaticRTProvider{rt: rt})
			manager.SetRetryConfig(0, 0, 0)
			manager.RegisterExecutor(exec)

			model := "gemini-4-argon-issue9029-oauth-prep-" + mode
			auth1 := newIssue7882Auth("issue9029-oauth-expired-1-"+mode, "https://example.invalid")
			delete(auth1.Metadata, "project_id")
			auth1.Metadata["access_token"] = ""
			auth1.Metadata["refresh_token"] = "ref-expired-1"
			auth1.Metadata["expired"] = time.Now().Add(-10 * time.Minute).Format(time.RFC3339)
			auth1.Attributes = map[string]string{
				cliproxyauth.AttributeAuthKind: cliproxyauth.AuthKindOAuth,
				"priority":                     "100",
			}
			auth2 := newIssue7882Auth("issue9029-oauth-healthy-2-"+mode, "https://example.invalid")
			auth2.Metadata["access_token"] = "tok-healthy-2"
			auth2.Attributes = map[string]string{
				cliproxyauth.AttributeAuthKind: cliproxyauth.AuthKindOAuth,
				"priority":                     "10",
			}

			reg := registry.GetGlobalRegistry()
			for _, a := range []*cliproxyauth.Auth{auth1, auth2} {
				a.Status = cliproxyauth.StatusActive
				reg.RegisterClient(a.ID, "antigravity", []*registry.ModelInfo{{ID: model}})
				id := a.ID
				authRef := a
				t.Cleanup(func() {
					reg.UnregisterClient(id)
					closeAntigravityAuthIdleTransports(authRef)
				})
				if _, errReg := manager.Register(context.Background(), a); errReg != nil {
					t.Fatalf("Register(%s) error = %v", a.ID, errReg)
				}
			}

			ctx := cliproxyauth.WithSkipPersist(context.Background())
			opts := cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatAntigravity,
				ResponseFormat: sdktranslator.FormatAntigravity,
				Stream:         stream,
			}

			var payload []byte
			var errRun error
			if stream {
				var res *cliproxyexecutor.StreamResult
				res, errRun = manager.ExecuteStream(ctx, []string{"antigravity"}, cliproxyexecutor.Request{Model: model, Payload: reqPayload}, opts)
				if errRun == nil {
					for chunk := range res.Chunks {
						if chunk.Err != nil {
							errRun = chunk.Err
							break
						}
						payload = append(payload, chunk.Payload...)
					}
				}
			} else {
				var resp cliproxyexecutor.Response
				resp, errRun = manager.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{Model: model, Payload: reqPayload}, opts)
				payload = resp.Payload
			}
			if errRun != nil {
				t.Fatalf("%s error = %v, want nil (failover after redacted OAuth 403 VALIDATION_REQUIRED)", mode, errRun)
			}
			if !strings.Contains(string(payload), "oauth-prepare-failover-ok") {
				t.Fatalf("%s payload = %q, want oauth-prepare-failover-ok", mode, string(payload))
			}

			mu.Lock()
			gotOAuthHits := oauthHits
			gotInferTokens := append([]string(nil), inferTokens...)
			mu.Unlock()
			if gotOAuthHits != 1 {
				t.Fatalf("%s oauthHits = %d, want 1", mode, gotOAuthHits)
			}
			if len(gotInferTokens) != 1 || gotInferTokens[0] != "tok-healthy-2" {
				t.Fatalf("%s inferTokens = %v, want [tok-healthy-2]", mode, gotInferTokens)
			}

			snap1, ok := manager.GetByID(auth1.ID)
			if !ok || snap1 == nil {
				t.Fatalf("auth %s missing", auth1.ID)
			}
			if !snap1.NextRetryAfter.After(time.Now()) {
				t.Fatalf("auth %s expected cooldown after OAuth 403 VALIDATION_REQUIRED, got nextRetry=%v", auth1.ID, snap1.NextRetryAfter)
			}
			if snap1.LastError != nil {
				for _, leaked := range []string{"ya29.a0AfB_issue9029Secret", "opaque-issue9029-refresh-secret"} {
					if strings.Contains(snap1.LastError.Message, leaked) {
						t.Fatalf("auth %s LastError leaked secret %q: %q", auth1.ID, leaked, snap1.LastError.Message)
					}
				}
			}
		})
	}

	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "typed_details_with_validation_in_message", body: oauthMixedPolicyBody},
		{name: "untyped_details_with_validation_in_message", body: oauthMixedUntypedPolicyBody},
	} {
		t.Run("mixed_validation_and_ai_policy_in_oauth_refresh_still_stops/"+tc.name, func(t *testing.T) {
			resetAntigravityCreditsRetryState()
			t.Cleanup(resetAntigravityCreditsRetryState)

			var inferHits int
			rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				if r.Body != nil {
					_, _ = io.ReadAll(r.Body)
				}
				if strings.Contains(r.URL.Host, "oauth2.googleapis.com") {
					return &http.Response{
						StatusCode: http.StatusForbidden,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(tc.body)),
					}, nil
				}
				inferHits++
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(successBody)),
				}, nil
			})

			cfg := &config.Config{
				OAuthRequestScopedErrors: map[string][]config.RequestScopedErrorRule{
					"antigravity": {
						{
							Status: http.StatusForbidden,
							Match:  []string{"VALIDATION_REQUIRED"},
							Action: cliproxyauth.RequestScopedActionContinueAndCooldown,
						},
					},
				},
			}
			exec := NewAntigravityExecutor(cfg)
			manager := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
			manager.SetConfig(cfg)
			manager.SetRoundTripperProvider(issue7751StaticRTProvider{rt: rt})
			manager.SetRetryConfig(0, 0, 0)
			manager.RegisterExecutor(exec)

			model := "gemini-4-argon-issue9029-oauth-mixed-" + tc.name
			auth1 := newIssue7882Auth("issue9029-oauth-mixed-1-"+tc.name, "https://example.invalid")
			delete(auth1.Metadata, "project_id")
			auth1.Metadata["access_token"] = ""
			auth1.Metadata["refresh_token"] = "ref-mixed-1-" + tc.name
			auth1.Metadata["expired"] = time.Now().Add(-10 * time.Minute).Format(time.RFC3339)
			auth1.Attributes = map[string]string{
				cliproxyauth.AttributeAuthKind: cliproxyauth.AuthKindOAuth,
				"priority":                     "100",
			}
			auth2 := newIssue7882Auth("issue9029-oauth-mixed-2-"+tc.name, "https://example.invalid")
			auth2.Metadata["access_token"] = "tok-mixed-2-" + tc.name
			auth2.Attributes = map[string]string{
				cliproxyauth.AttributeAuthKind: cliproxyauth.AuthKindOAuth,
				"priority":                     "10",
			}

			reg := registry.GetGlobalRegistry()
			for _, a := range []*cliproxyauth.Auth{auth1, auth2} {
				a.Status = cliproxyauth.StatusActive
				reg.RegisterClient(a.ID, "antigravity", []*registry.ModelInfo{{ID: model}})
				id := a.ID
				authRef := a
				t.Cleanup(func() {
					reg.UnregisterClient(id)
					closeAntigravityAuthIdleTransports(authRef)
				})
				if _, errReg := manager.Register(context.Background(), a); errReg != nil {
					t.Fatalf("Register(%s) error = %v", a.ID, errReg)
				}
			}

			_, errRun := manager.Execute(cliproxyauth.WithSkipPersist(context.Background()), []string{"antigravity"}, cliproxyexecutor.Request{Model: model, Payload: reqPayload}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatAntigravity,
				ResponseFormat: sdktranslator.FormatAntigravity,
			})
			if errRun == nil {
				t.Fatal("expected mixed OAuth 403 VALIDATION_REQUIRED + AI_POLICY_REQUIRED to stop, got nil")
			}
			if !strings.Contains(errRun.Error(), "VALIDATION_REQUIRED") {
				t.Fatalf("errRun = %v, want redacted message preserving VALIDATION_REQUIRED text", errRun)
			}
			if inferHits != 0 {
				t.Fatalf("inferHits = %d, want 0 (must not fail over to sibling credential)", inferHits)
			}
		})
	}
}
