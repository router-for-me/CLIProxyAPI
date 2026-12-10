package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type issue8816PartialReadCloser struct {
	data []byte
	pos  int
	err  error
}

func (r *issue8816PartialReadCloser) Read(p []byte) (int, error) {
	if r.pos < len(r.data) {
		n := copy(p, r.data[r.pos:])
		r.pos += n
		return n, nil
	}
	return 0, r.err
}

func (*issue8816PartialReadCloser) Close() error { return nil }

func TestIssue8816_AccessTokenExpiredOn401NotTerminal(t *testing.T) {
	expired401 := []byte(`{"error":{"code":401,"status":"UNAUTHENTICATED","message":"Access token expired.","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`)
	billing401 := []byte(`{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"BILLING_DISABLED"}]}}`)
	mixedBilling401 := []byte(`{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"BILLING_DISABLED"}]}}`)
	mixedReqOnly401 := []byte(`{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED"}]}}`)
	suspendedMeta401 := []byte(`{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED","metadata":{"service_suspended_enforcement_id":"enforced-1"}}]}}`)

	t.Run("parseAntigravityPolicyErrorForStatus excludes ACCESS_TOKEN_EXPIRED on HTTP 401", func(t *testing.T) {
		if reason, credTerm, reqTerm := parseAntigravityPolicyErrorForStatus(http.StatusUnauthorized, expired401); reason != "" || credTerm || reqTerm {
			t.Fatalf("parseAntigravityPolicyErrorForStatus(401, ACCESS_TOKEN_EXPIRED) = (%q, %v, %v), want (empty, false, false)", reason, credTerm, reqTerm)
		}
		if reason, credTerm, reqTerm := parseAntigravityPolicyErrorForStatus(http.StatusUnauthorized, mixedBilling401); reason != "BILLING_DISABLED" || !credTerm || reqTerm {
			t.Fatalf("parseAntigravityPolicyErrorForStatus(401, mixed billing) = (%q, %v, %v), want (BILLING_DISABLED, true, false)", reason, credTerm, reqTerm)
		}
		if reason, credTerm, reqTerm := parseAntigravityPolicyErrorForStatus(http.StatusUnauthorized, mixedReqOnly401); reason != "AI_POLICY_REQUIRED" || credTerm || !reqTerm {
			t.Fatalf("parseAntigravityPolicyErrorForStatus(401, mixed request-only) = (%q, %v, %v), want (AI_POLICY_REQUIRED, false, true)", reason, credTerm, reqTerm)
		}
		if reason, credTerm, reqTerm := parseAntigravityPolicyErrorForStatus(http.StatusUnauthorized, suspendedMeta401); reason != "SERVICE_SUSPENDED" || !credTerm || reqTerm {
			t.Fatalf("parseAntigravityPolicyErrorForStatus(401, suspended metadata) = (%q, %v, %v), want (SERVICE_SUSPENDED, true, false)", reason, credTerm, reqTerm)
		}
		if reason, credTerm, reqTerm := parseAntigravityPolicyErrorForStatus(http.StatusForbidden, expired401); reason != "ACCESS_TOKEN_EXPIRED" || !credTerm || reqTerm {
			t.Fatalf("parseAntigravityPolicyErrorForStatus(403, ACCESS_TOKEN_EXPIRED) = (%q, %v, %v), want (ACCESS_TOKEN_EXPIRED, true, false)", reason, credTerm, reqTerm)
		}
	})

	t.Run("read-error retry blockers do not block HTTP 401 ACCESS_TOKEN_EXPIRED", func(t *testing.T) {
		if antigravityReadErrorRetryBlocked(http.StatusUnauthorized, nil, expired401) {
			t.Fatal("antigravityReadErrorRetryBlocked(401, ACCESS_TOKEN_EXPIRED) = true, want false")
		}
		if !antigravityReadErrorRetryBlocked(http.StatusUnauthorized, nil, billing401) {
			t.Fatal("antigravityReadErrorRetryBlocked(401, BILLING_DISABLED) = false, want true")
		}
		if antigravityContinuationReadErrorRetryBlocked(http.StatusUnauthorized, nil, expired401) {
			t.Fatal("antigravityContinuationReadErrorRetryBlocked(401, ACCESS_TOKEN_EXPIRED) = true, want false")
		}
		if !antigravityContinuationReadErrorRetryBlocked(http.StatusUnauthorized, nil, billing401) {
			t.Fatal("antigravityContinuationReadErrorRetryBlocked(401, BILLING_DISABLED) = false, want true")
		}
	})

	t.Run("Execute retries transient read error on 401 ACCESS_TOKEN_EXPIRED and recovers via refresh", func(t *testing.T) {
		oldSleep := antigravityTPURetrySleep
		antigravityTPURetrySleep = func(context.Context, time.Duration) error { return nil }
		t.Cleanup(func() { antigravityTPURetrySleep = oldSleep })

		var inferenceCalls atomic.Int32
		var oauthCalls atomic.Int32
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				oauthCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"fresh-8816-token","expires_in":3600}`)),
				}, nil
			}
			n := inferenceCalls.Add(1)
			switch n {
			case 1:
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body: &issue8816PartialReadCloser{
						data: expired401,
						err:  errors.New("TPU DEVICE RETURNED ERROR"),
					},
				}, nil
			case 2:
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(string(expired401))),
				}, nil
			default:
				if req.Header.Get("Authorization") != "Bearer fresh-8816-token" {
					t.Errorf("attempt %d Authorization = %q, want Bearer fresh-8816-token", n, req.Header.Get("Authorization"))
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"recovered-after-read-retry-8816"}]},"finishReason":"STOP"}]}}`)),
				}, nil
			}
		})

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newAntigravity401TestAuth("issue8816-read-retry", "https://ag-8816-read.test", "stale-8816-token", "rt-8816-read")
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

		ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(rt))
		resp, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-flash",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatGemini,
			ResponseFormat: sdktranslator.FormatGemini,
		})
		if errExec != nil || !strings.Contains(string(resp.Payload), "recovered-after-read-retry-8816") {
			t.Fatalf("Execute() = (%q, %v), want recovery after read-error retry + 401 refresh", string(resp.Payload), errExec)
		}
		if inferenceCalls.Load() != 3 || oauthCalls.Load() != 1 {
			t.Fatalf("calls inference=%d oauth=%d, want 3/1", inferenceCalls.Load(), oauthCalls.Load())
		}
	})
}

func TestIssue8816_AICodeScopeGrantedFalseAllowsPoolFailover(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")
	now := time.Now()
	futureExp := now.Add(24 * time.Hour).Format(time.RFC3339)

	t.Run("ensureAICodeAccessTokenWithRejectedAndFlags returns credentialScoped 403 without requestStop", func(t *testing.T) {
		exec := NewAntigravityExecutor(&config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		})
		auth := &cliproxyauth.Auth{
			ID:       "issue8816-scope-false-unit",
			Provider: "antigravity",
			Metadata: map[string]any{
				"aicode_scope_granted": false,
				"refresh_token":        "grant-denied",
				"paid_tier":            "g1-pro-tier",
			},
		}
		_, errMint := exec.ensureAICodeAccessTokenWithRejectedAndFlags(t.Context(), auth, "", nil)
		s, ok := errors.AsType[statusErr](errMint)
		if !ok {
			t.Fatalf("errMint = %T (%v), want statusErr", errMint, errMint)
		}
		if s.StatusCode() != http.StatusForbidden || !s.IsCredentialScoped() || s.IsRequestScoped() || s.IsRequestStop() {
			t.Fatalf("statusErr = (code=%d credScoped=%v reqScoped=%v reqStop=%v), want (403, true, false, false)",
				s.StatusCode(), s.IsCredentialScoped(), s.IsRequestScoped(), s.IsRequestStop())
		}
	})

	t.Run("fetchAntigravityAICodeQuotaStatus classifies aicode_scope_granted=false as ScopeInsufficient", func(t *testing.T) {
		exec := NewAntigravityExecutor(&config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
		})
		auth := &cliproxyauth.Auth{
			ID:       "issue8816-scope-false-probe",
			Provider: "antigravity",
			Metadata: map[string]any{
				"aicode_scope_granted": false,
				"refresh_token":        "grant-denied-probe",
				"paid_tier":            "g1-pro-tier",
			},
		}
		_, _, _, status, errProbe := exec.fetchAntigravityAICodeQuotaStatus(t.Context(), auth, cliproxyauth.AntigravityModelSelection{ID: "gemini-2.5-flash"}, false)
		if status != sdkAuth.AntigravityProbeStatusScopeInsufficient || !errors.Is(errProbe, errAICodeScopeMissing) {
			t.Fatalf("fetchAntigravityAICodeQuotaStatus = (status=%v, err=%v), want (ScopeInsufficient, errAICodeScopeMissing)", status, errProbe)
		}
	})

	for _, streamMode := range []bool{false, true} {
		modeName := "Execute"
		if streamMode {
			modeName = "ExecuteStream"
		}
		t.Run("Manager."+modeName+"_fails_over_from_aicode_scope_granted_false_to_eligible_sibling", func(t *testing.T) {
			var mintCalls atomic.Int32
			var v1alphaCalls atomic.Int32
			var v1internalCalls atomic.Int32

			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				switch {
				case req.URL.String() == "https://oauth2.googleapis.com/token":
					mintCalls.Add(1)
					bodyBytes, _ := io.ReadAll(req.Body)
					if strings.Contains(string(bodyBytes), "grant-denied-a") {
						t.Errorf("unexpected token mint for scope-denied credential A")
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-tok-b","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
					}, nil
				case strings.HasPrefix(req.URL.String(), "https://aicode.googleapis.com/"):
					v1alphaCalls.Add(1)
					if req.Header.Get("Authorization") != "Bearer aicode-tok-b" {
						t.Errorf("v1alpha Authorization = %q, want Bearer aicode-tok-b", req.Header.Get("Authorization"))
					}
					if streamMode {
						sse := `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"failover-stream-ok-b"}]},"finishReason":"STOP"}]}` + "\n\n"
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
							Body:       io.NopCloser(strings.NewReader(sse)),
						}, nil
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"failover-exec-ok-b"}]},"finishReason":"STOP"}]}`)),
					}, nil
				default:
					v1internalCalls.Add(1)
					t.Errorf("unexpected fallback request to %s", req.URL.String())
					return nil, errors.New("unexpected fallback request")
				}
			})

			model := "gemini-2.5-flash"
			cfg := &config.Config{
				Antigravity: config.AntigravityConfig{
					AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
				},
			}
			exec := NewAntigravityExecutor(cfg)
			manager := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
			manager.SetRetryConfig(2, 0, 0)
			manager.RegisterExecutor(exec)
			reg := registry.GetGlobalRegistry()

			authA := &cliproxyauth.Auth{
				ID:       "01-issue8816-denied-" + modeName,
				Provider: "antigravity",
				Status:   cliproxyauth.StatusActive,
				Metadata: map[string]any{
					"access_token":         "broad-a",
					"refresh_token":        "grant-denied-a",
					"project_id":           "proj-a",
					"paid_tier":            "g1-pro-tier",
					"aicode_scope_granted": false,
					"expired":              futureExp,
				},
			}
			authB := &cliproxyauth.Auth{
				ID:       "02-issue8816-granted-" + modeName,
				Provider: "antigravity",
				Status:   cliproxyauth.StatusActive,
				Metadata: map[string]any{
					"access_token":         "broad-b",
					"refresh_token":        "grant-ok-b",
					"project_id":           "proj-b",
					"paid_tier":            "g1-pro-tier",
					"aicode_scope_granted": true,
					"expired":              futureExp,
				},
			}
			reg.RegisterClient(authA.ID, "antigravity", []*registry.ModelInfo{{ID: model}})
			reg.RegisterClient(authB.ID, "antigravity", []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() {
				reg.UnregisterClient(authA.ID)
				reg.UnregisterClient(authB.ID)
				closeAntigravityAuthIdleTransports(authA)
				closeAntigravityAuthIdleTransports(authB)
				deleteAICodeCachedToken(antigravityAICodeCacheKey(authA))
				deleteAICodeCachedToken(antigravityAICodeCacheKey(authB))
			})
			if _, errReg := manager.Register(context.Background(), authA); errReg != nil {
				t.Fatalf("Register(authA) = %v", errReg)
			}
			if _, errReg := manager.Register(context.Background(), authB); errReg != nil {
				t.Fatalf("Register(authB) = %v", errReg)
			}

			ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(rt))
			req := cliproxyexecutor.Request{
				Model:   model,
				Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`),
			}
			opts := cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatGemini,
				ResponseFormat: sdktranslator.FormatGemini,
			}

			if streamMode {
				streamRes, errStream := manager.ExecuteStream(ctx, []string{"antigravity"}, req, opts)
				if errStream != nil {
					t.Fatalf("Manager.ExecuteStream() error = %v, want failover to authB", errStream)
				}
				var combined strings.Builder
				for ch := range streamRes.Chunks {
					if ch.Err != nil {
						t.Fatalf("stream chunk error = %v", ch.Err)
					}
					combined.Write(ch.Payload)
				}
				if !strings.Contains(combined.String(), "failover-stream-ok-b") {
					t.Fatalf("stream payload = %q, want failover-stream-ok-b", combined.String())
				}
			} else {
				resp, errExec := manager.Execute(ctx, []string{"antigravity"}, req, opts)
				if errExec != nil || !strings.Contains(string(resp.Payload), "failover-exec-ok-b") {
					t.Fatalf("Manager.Execute() = (%q, %v), want failover-exec-ok-b", string(resp.Payload), errExec)
				}
			}
			if mintCalls.Load() != 1 || v1alphaCalls.Load() != 1 || v1internalCalls.Load() != 0 {
				t.Fatalf("calls mint=%d v1alpha=%d v1internal=%d, want 1/1/0", mintCalls.Load(), v1alphaCalls.Load(), v1internalCalls.Load())
			}
			updatedA, okA := manager.GetByID(authA.ID)
			if !okA || updatedA == nil || !updatedA.Unavailable {
				t.Fatalf("authA after failover = %+v, want Unavailable=true (credential-scoped cooldown)", updatedA)
			}
		})
	}
}

type issue8816StreamResultHook struct {
	cliproxyauth.NoopHook
	resultCh chan cliproxyauth.Result
}

func (h *issue8816StreamResultHook) OnResult(_ context.Context, res cliproxyauth.Result) {
	select {
	case h.resultCh <- res:
	default:
	}
}

type issue8816GatedStreamBody struct {
	firstFrame  []byte
	secondFrame []byte
	release     <-chan struct{}
	step        int
}

func (b *issue8816GatedStreamBody) Read(p []byte) (int, error) {
	switch b.step {
	case 0:
		b.step = 1
		return copy(p, b.firstFrame), nil
	case 1:
		<-b.release
		b.step = 2
		return copy(p, b.secondFrame), nil
	default:
		return 0, io.EOF
	}
}

func (*issue8816GatedStreamBody) Close() error { return nil }

func TestIssue8816_AntigravityStreamDeliversTerminalTOSErrorOnCancel(t *testing.T) {
	model := "gemini-2.5-flash"
	releaseTOS := make(chan struct{})
	firstFrame := []byte(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]}}]}}` + "\n\n")
	tosFrame := []byte(`data: {"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"appeal_url":"https://support.google.com/appeal/8816-stream"}}]}}` + "\n\n")

	cfg := &config.Config{}
	exec := NewAntigravityExecutor(cfg)
	hook := &issue8816StreamResultHook{resultCh: make(chan cliproxyauth.Result, 4)}
	manager := cliproxyauth.NewManager(nil, nil, hook)
	manager.SetRetryConfig(0, 0, 0)
	manager.RegisterExecutor(exec)

	auth := &cliproxyauth.Auth{
		ID:       "issue8816-real-stream-tos",
		Provider: "antigravity",
		Status:   cliproxyauth.StatusActive,
		Metadata: map[string]any{
			"access_token": "at-issue8816-stream",
			"expired":      time.Now().Add(time.Hour).Format(time.RFC3339),
			"project_id":   "proj-8816",
		},
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body: &issue8816GatedStreamBody{
					firstFrame:  firstFrame,
					secondFrame: tosFrame,
					release:     releaseTOS,
				},
			}, nil
		}),
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = context.WithValue(ctx, "cliproxy.roundtripper", client.Transport)

	req := cliproxyexecutor.Request{
		Model:   model,
		Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
	}
	opts := cliproxyexecutor.Options{
		Stream:          true,
		SourceFormat:    sdktranslator.FormatGemini,
		OriginalRequest: req.Payload,
	}

	streamRes, errStream := manager.ExecuteStream(ctx, []string{"antigravity"}, req, opts)
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v, want nil after first payload chunk", errStream)
	}

	// Cancel while the wrapper is blocked forwarding the first chunk to the
	// unread downstream channel, then release the in-band 403 TOS_VIOLATION
	// frame from the real AntigravityExecutor stream goroutine.
	cancel()
	close(releaseTOS)
	for range streamRes.Chunks {
	}

	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case res := <-hook.resultCh:
		if res.Success {
			t.Fatalf("recorded result = Success, want failed TOS_VIOLATION result")
		}
	case <-timer.C:
		t.Fatal("timed out waiting for canceled real-executor TOS_VIOLATION result to be recorded")
	}

	current, ok := manager.GetByID(auth.ID)
	if !ok || current == nil {
		t.Fatalf("GetByID(%q) missing auth", auth.ID)
	}
	if !current.Disabled || current.Status != cliproxyauth.StatusDisabled || current.StatusMessage != "tos_violation" {
		t.Fatalf("auth state = (disabled=%v status=%q statusMsg=%q), want disabled/tos_violation",
			current.Disabled, current.Status, current.StatusMessage)
	}
}
