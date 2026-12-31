package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestIssue8696_AntigravityExecutorInSession401InvalidGrantPersistsAndFailsOver(t *testing.T) {
	runCase := func(t *testing.T, name string, bound bool) {
		t.Helper()
		const modelID = "gemini-2.5-flash"
		revokedID := "ag-exec-8696-" + name + "-a-revoked"
		healthyID := "ag-exec-8696-" + name + "-b-healthy"
		revokedRT := "revoked-rt-exec-8696-" + name

		var oauthCalls atomic.Int32
		var revokedAPICalls atomic.Int32
		var healthyAPICalls atomic.Int32

		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.URL.String() == "https://oauth2.googleapis.com/token":
				oauthCalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusBadRequest,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`)),
					Request:    req,
				}, nil
			case strings.Contains(req.URL.Path, "generateContent"):
				authHeader := req.Header.Get("Authorization")
				if authHeader == "Bearer stale-access-"+name {
					revokedAPICalls.Add(1)
					return &http.Response{
						StatusCode: http.StatusUnauthorized,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"status":"UNAUTHENTICATED","message":"Request had invalid authentication credentials.","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`)),
						Request:    req,
					}, nil
				}
				if authHeader == "Bearer healthy-access-"+name {
					healthyAPICalls.Add(1)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok-from-healthy"}]}}]}}`)),
						Request:    req,
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":"unexpected bearer"}`)),
					Request:    req,
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{}`)),
					Request:    req,
				}, nil
			}
		})

		manager := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
		manager.SetRoundTripperProvider(issue7749StaticRTProvider{rt: transport})
		manager.SetRetryConfig(2, 0, 0)
		exec := NewAntigravityExecutor(&config.Config{})
		manager.RegisterExecutor(exec)

		reg := registry.GetGlobalRegistry()
		for _, auth := range []*cliproxyauth.Auth{
			{
				ID:       revokedID,
				Provider: "antigravity",
				Status:   cliproxyauth.StatusActive,
				Metadata: map[string]any{
					"type":          "antigravity",
					"email":         revokedID + "@example.com",
					"project_id":    "proj-revoked-" + name,
					"access_token":  "stale-access-" + name,
					"refresh_token": revokedRT,
					"expired":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				},
			},
			{
				ID:       healthyID,
				Provider: "antigravity",
				Status:   cliproxyauth.StatusActive,
				Metadata: map[string]any{
					"type":          "antigravity",
					"email":         healthyID + "@example.com",
					"project_id":    "proj-healthy-" + name,
					"access_token":  "healthy-access-" + name,
					"refresh_token": "healthy-rt-" + name,
					"expired":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				},
			},
		} {
			reg.RegisterClient(auth.ID, "antigravity", []*registry.ModelInfo{{ID: modelID}})
			id := auth.ID
			t.Cleanup(func() { reg.UnregisterClient(id) })
			if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
				t.Fatalf("Register(%s) error = %v", auth.ID, errReg)
			}
		}

		payload := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
		if bound {
			payload = []byte(`{"contents":[{"role":"model","parts":[{"thoughtSignature":"opaque-exec-bound-sig"}]},{"role":"user","parts":[{"text":"continue"}]}]}`)
		}
		req := cliproxyexecutor.Request{
			Model:   modelID,
			Payload: payload,
		}
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatGemini,
			OriginalRequest: payload,
		}

		resp, errExec := manager.Execute(context.Background(), []string{"antigravity"}, req, opts)
		if bound {
			if errExec == nil {
				t.Fatal("bound Execute() = nil, want error refusing cross-account replay")
			}
			if healthyAPICalls.Load() != 0 {
				t.Fatalf("bound request unexpectedly hit healthy sibling: healthyAPICalls=%d", healthyAPICalls.Load())
			}
		} else {
			if errExec != nil {
				t.Fatalf("ordinary Execute() error = %v, want immediate failover to healthy sibling", errExec)
			}
			if !strings.Contains(string(resp.Payload), "ok-from-healthy") {
				t.Fatalf("ordinary Execute() payload = %q, want ok-from-healthy", string(resp.Payload))
			}
			if healthyAPICalls.Load() != 1 {
				t.Fatalf("healthyAPICalls = %d, want 1", healthyAPICalls.Load())
			}
		}

		if oauthCalls.Load() != 1 {
			t.Fatalf("oauthCalls = %d, want 1 (no duplicate OAuth call)", oauthCalls.Load())
		}
		if revokedAPICalls.Load() != 1 {
			t.Fatalf("revokedAPICalls = %d, want 1", revokedAPICalls.Load())
		}

		revokedSnap, ok := manager.GetByID(revokedID)
		if !ok || revokedSnap == nil {
			t.Fatalf("GetByID(%s) returned nil", revokedID)
		}
		if !revokedSnap.RequiresSignIn || revokedSnap.Status != cliproxyauth.StatusError || !revokedSnap.Unavailable || revokedSnap.RejectedRefreshToken != revokedRT || !revokedSnap.NextRefreshAfter.IsZero() {
			t.Fatalf("revokedSnap = (RequiresSignIn=%v Status=%q Unavailable=%v RejectedRefreshToken=%q NextRefreshAfter=%v), want terminal unscheduled state",
				revokedSnap.RequiresSignIn, revokedSnap.Status, revokedSnap.Unavailable, revokedSnap.RejectedRefreshToken, revokedSnap.NextRefreshAfter)
		}
	}

	t.Run("ordinary_unbound_request", func(t *testing.T) {
		runCase(t, "unbound", false)
	})
	t.Run("bound_request_with_thought_signature", func(t *testing.T) {
		runCase(t, "bound", true)
	})
}

func TestIssue8696_AntigravityExecutorForegroundRefreshHonors403And400Backoff(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{
			name:   "non_tos_403",
			status: http.StatusForbidden,
			body:   `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"permission denied"}}`,
		},
		{
			name:   "bad_request_400_scope",
			status: http.StatusBadRequest,
			body:   `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"insufficient authentication scopes","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const modelID1 = "gemini-2.5-flash"
			const modelID2 = "gemini-2.5-pro"
			authID := "ag-exec-8696-fg-backoff-" + tc.name
			var oauthCalls atomic.Int32

			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() == "https://oauth2.googleapis.com/token" {
					oauthCalls.Add(1)
					return &http.Response{
						StatusCode: tc.status,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(tc.body)),
						Request:    req,
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"unexpected"}]}}]}}`)),
					Request:    req,
				}, nil
			})

			manager := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
			manager.SetConfig(&config.Config{DisableCooling: true})
			manager.SetRoundTripperProvider(issue7749StaticRTProvider{rt: transport})
			manager.SetRetryConfig(0, 0, 0)
			exec := NewAntigravityExecutor(&config.Config{})
			manager.RegisterExecutor(exec)

			// Access token is still unexpired (expires in 2m) but inside Antigravity's
			// proactive refresh lead window, exercising ensureAccessToken -> RefreshExecutionAuth.
			cred := &cliproxyauth.Auth{
				ID:       authID,
				Provider: "antigravity",
				Status:   cliproxyauth.StatusActive,
				Metadata: map[string]any{
					"type":          "antigravity",
					"email":         authID + "@example.com",
					"project_id":    "proj-" + tc.name,
					"access_token":  "near-expiry-access-" + tc.name,
					"refresh_token": "rt-" + tc.name,
					"expired":       time.Now().Add(2 * time.Minute).UTC().Format(time.RFC3339),
				},
			}
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(authID, "antigravity", []*registry.ModelInfo{{ID: modelID1}, {ID: modelID2}})
			t.Cleanup(func() { reg.UnregisterClient(authID) })
			if _, errReg := manager.Register(context.Background(), cred); errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}

			payload := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, OriginalRequest: payload}

			_, errFirst := manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: modelID1, Payload: payload}, opts)
			if errFirst == nil {
				t.Fatalf("first Execute() = nil, want HTTP %d error", tc.status)
			}
			if gotStatus := antigravityStatusCodeFromError(errFirst); gotStatus != tc.status {
				t.Fatalf("first Execute() status = %d, want %d (err=%v)", gotStatus, tc.status, errFirst)
			}

			// Use a second model so the credential is NOT blocked by modelID1's 403 cooldown
			// and is guaranteed to reach AntigravityExecutor.ensureAccessToken -> RefreshExecutionAuth.
			_, errSecond := manager.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{Model: modelID2, Payload: payload}, opts)
			if errSecond == nil {
				t.Fatalf("second Execute() = nil, want cached HTTP %d error inside backoff window", tc.status)
			}
			if gotStatus := antigravityStatusCodeFromError(errSecond); gotStatus != tc.status {
				t.Fatalf("second Execute() status = %d, want cached %d (not cooldown 503; err=%v)", gotStatus, tc.status, errSecond)
			}

			if gotCalls := oauthCalls.Load(); gotCalls != 1 {
				t.Fatalf("/token calls across two foreground Execute calls = %d, want 1", gotCalls)
			}
			snap, ok := manager.GetByID(authID)
			if !ok || snap == nil {
				t.Fatalf("GetByID(%s) returned nil", authID)
			}
			if !snap.NextRefreshAfter.After(time.Now()) {
				t.Fatalf("NextRefreshAfter = %v, want future backoff timestamp", snap.NextRefreshAfter)
			}
		})
	}
}

func TestIssue8696_AntigravityExecutorCachedRevokedGrantOn401FailsOverWithoutOAuth(t *testing.T) {
	const modelID = "gemini-2.5-flash"
	const revokedID = "ag-exec-8696-cached-a-revoked"
	const healthyID = "ag-exec-8696-cached-b-healthy"
	const revokedRT = "revoked-rt-cached-8696"
	const staleToken = "unexpired-then-401-access"

	var oauthCalls atomic.Int32
	var revokedAPICalls atomic.Int32
	var healthyAPICalls atomic.Int32

	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.URL.String() == "https://oauth2.googleapis.com/token":
			oauthCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`)),
				Request:    req,
			}, nil
		case strings.Contains(req.URL.Path, "generateContent"):
			switch req.Header.Get("Authorization") {
			case "Bearer " + staleToken:
				revokedAPICalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"status":"UNAUTHENTICATED","message":"Request had invalid authentication credentials.","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`)),
					Request:    req,
				}, nil
			case "Bearer healthy-cached-access":
				healthyAPICalls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok-cached-failover"}]}}]}}`)),
					Request:    req,
				}, nil
			}
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{}`)),
			Request:    req,
		}, nil
	})

	manager := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
	manager.SetRoundTripperProvider(issue7749StaticRTProvider{rt: transport})
	manager.SetRetryConfig(2, 0, 0)
	exec := NewAntigravityExecutor(&config.Config{})
	manager.RegisterExecutor(exec)

	reg := registry.GetGlobalRegistry()
	for _, auth := range []*cliproxyauth.Auth{
		{
			ID:       revokedID,
			Provider: "antigravity",
			Status:   cliproxyauth.StatusActive,
			Metadata: map[string]any{
				"type":          "antigravity",
				"email":         revokedID + "@example.com",
				"project_id":    "proj-cached-a",
				"access_token":  staleToken,
				"refresh_token": revokedRT,
				"expired":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			},
		},
		{
			ID:       healthyID,
			Provider: "antigravity",
			Status:   cliproxyauth.StatusActive,
			Metadata: map[string]any{
				"type":          "antigravity",
				"email":         healthyID + "@example.com",
				"project_id":    "proj-cached-b",
				"access_token":  "healthy-cached-access",
				"refresh_token": "healthy-cached-rt",
				"expired":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			},
		},
	} {
		reg.RegisterClient(auth.ID, "antigravity", []*registry.ModelInfo{{ID: modelID}})
		id := auth.ID
		t.Cleanup(func() { reg.UnregisterClient(id) })
		if _, errReg := manager.Register(context.Background(), auth); errReg != nil {
			t.Fatalf("Register(%s) error = %v", auth.ID, errReg)
		}
	}

	// Step 1: Proactive/forced refresh records terminal invalid_grant while access_token
	// is still unexpired, leaving the credential active for remaining access_token lifetime.
	refreshCtx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	if _, errPre := manager.ForceRefreshAuth(refreshCtx, revokedID); errPre == nil {
		t.Fatal("ForceRefreshAuth() = nil, want invalid_grant error")
	}
	if oauthCalls.Load() != 1 {
		t.Fatalf("oauthCalls after ForceRefreshAuth = %d, want 1", oauthCalls.Load())
	}
	preSnap, _ := manager.GetByID(revokedID)
	if !preSnap.RequiresSignIn || preSnap.RejectedRefreshToken != revokedRT || preSnap.Unavailable {
		t.Fatalf("preSnap = (RequiresSignIn=%v RejectedRefreshToken=%q Unavailable=%v), want active with cached revoked grant",
			preSnap.RequiresSignIn, preSnap.RejectedRefreshToken, preSnap.Unavailable)
	}

	// Step 2: Ordinary unbound request hits upstream 401 on revokedID; executor hits
	// cached revoked grant, makes ZERO additional /token calls, persists Unavailable/StatusError,
	// and fails over immediately to healthyID.
	payload := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	resp, errExec := manager.Execute(context.Background(), []string{"antigravity"},
		cliproxyexecutor.Request{Model: modelID, Payload: payload},
		cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, OriginalRequest: payload},
	)
	if errExec != nil {
		t.Fatalf("Execute() error = %v, want immediate failover to healthy sibling", errExec)
	}
	if !strings.Contains(string(resp.Payload), "ok-cached-failover") {
		t.Fatalf("Execute() payload = %q, want ok-cached-failover", string(resp.Payload))
	}
	if oauthCalls.Load() != 1 {
		t.Fatalf("oauthCalls after cached-revoked 401 failover = %d, want 1 (zero extra OAuth calls)", oauthCalls.Load())
	}
	if revokedAPICalls.Load() != 1 || healthyAPICalls.Load() != 1 {
		t.Fatalf("API calls = (revoked=%d healthy=%d), want (1, 1)", revokedAPICalls.Load(), healthyAPICalls.Load())
	}

	postSnap, _ := manager.GetByID(revokedID)
	if !postSnap.RequiresSignIn || postSnap.Status != cliproxyauth.StatusError || !postSnap.Unavailable || postSnap.RejectedAccessToken != staleToken || !postSnap.NextRefreshAfter.IsZero() {
		t.Fatalf("postSnap = (RequiresSignIn=%v Status=%q Unavailable=%v RejectedAccessToken=%q NextRefreshAfter=%v), want terminal unavailable state",
			postSnap.RequiresSignIn, postSnap.Status, postSnap.Unavailable, postSnap.RejectedAccessToken, postSnap.NextRefreshAfter)
	}

	t.Run("plain_cached_oauth_401_does_not_unlock_401_credential_lock", func(t *testing.T) {
		const modelID401 = "gemini-2.5-flash"
		const plain401ID = "ag-exec-8696-cached-plain401-a"
		const siblingID = "ag-exec-8696-cached-plain401-b"
		const plainRT = "rt-cached-plain401"
		const staleTok = "unexpired-plain401-access"

		var oauth401Calls atomic.Int32
		var first401Calls atomic.Int32
		var siblingCalls atomic.Int32

		rt401 := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.URL.String() == "https://oauth2.googleapis.com/token":
				oauth401Calls.Add(1)
				// Plain HTTP 401 without a verified TerminalOAuthGrantError payload.
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":"unauthorized_request","error_description":"temporary auth rejection"}`)),
					Request:    req,
				}, nil
			case strings.Contains(req.URL.Path, "generateContent"):
				switch req.Header.Get("Authorization") {
				case "Bearer " + staleTok:
					first401Calls.Add(1)
					return &http.Response{
						StatusCode: http.StatusUnauthorized,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"error":{"code":401,"status":"UNAUTHENTICATED","message":"Request had invalid authentication credentials.","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`)),
						Request:    req,
					}, nil
				case "Bearer sibling-plain401-access":
					siblingCalls.Add(1)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"unexpected-sibling"}]}}]}}`)),
						Request:    req,
					}, nil
				}
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{}`)),
				Request:    req,
			}, nil
		})

		mgr := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
		mgr.SetRoundTripperProvider(issue7749StaticRTProvider{rt: rt401})
		mgr.SetRetryConfig(2, 0, 0)
		mgr.RegisterExecutor(NewAntigravityExecutor(&config.Config{}))

		reg401 := registry.GetGlobalRegistry()
		for _, auth := range []*cliproxyauth.Auth{
			{
				ID:       plain401ID,
				Provider: "antigravity",
				Status:   cliproxyauth.StatusActive,
				Metadata: map[string]any{
					"type":          "antigravity",
					"email":         plain401ID + "@example.com",
					"project_id":    "proj-plain401-a",
					"access_token":  staleTok,
					"refresh_token": plainRT,
					"expired":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				},
			},
			{
				ID:       siblingID,
				Provider: "antigravity",
				Status:   cliproxyauth.StatusActive,
				Metadata: map[string]any{
					"type":          "antigravity",
					"email":         siblingID + "@example.com",
					"project_id":    "proj-plain401-b",
					"access_token":  "sibling-plain401-access",
					"refresh_token": "sibling-plain401-rt",
					"expired":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				},
			},
		} {
			reg401.RegisterClient(auth.ID, "antigravity", []*registry.ModelInfo{{ID: modelID401}})
			id := auth.ID
			t.Cleanup(func() { reg401.UnregisterClient(id) })
			if _, errReg := mgr.Register(context.Background(), auth); errReg != nil {
				t.Fatalf("Register(%s) error = %v", auth.ID, errReg)
			}
		}

		// Cache plain HTTP 401 (RejectedRefreshToken set, but RefreshError.Code != antigravity_terminal_oauth_grant).
		ctxPre := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt401))
		if _, errPre := mgr.ForceRefreshAuth(ctxPre, plain401ID); errPre == nil {
			t.Fatal("ForceRefreshAuth() = nil, want 401 error")
		}
		pre, _ := mgr.GetByID(plain401ID)
		if !pre.RequiresSignIn || pre.RejectedRefreshToken != plainRT {
			t.Fatalf("pre = (RequiresSignIn=%v RejectedRefreshToken=%q), want cached plain 401", pre.RequiresSignIn, pre.RejectedRefreshToken)
		}

		payload401 := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
		_, errExec := mgr.Execute(context.Background(), []string{"antigravity"},
			cliproxyexecutor.Request{Model: modelID401, Payload: payload401},
			cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, OriginalRequest: payload401},
		)
		if errExec == nil {
			t.Fatal("Execute() = nil, want error keeping 401 credential lock for non-revoked cached 401")
		}
		if siblingCalls.Load() != 0 {
			t.Fatalf("plain cached 401 unlocked 401 credential lock: siblingCalls=%d, want 0", siblingCalls.Load())
		}
		if oauth401Calls.Load() != 1 || first401Calls.Load() != 1 {
			t.Fatalf("counts = (oauth=%d first401=%d), want (1, 1)", oauth401Calls.Load(), first401Calls.Load())
		}
	})
}
