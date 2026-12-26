package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/googleultra"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/signature/signaturetest"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func testGoogleUltraExecutorConfig() *config.Config {
	return &config.Config{
		GoogleUltra: config.GoogleUltraConfig{
			ClientID:      "test-google-ultra-client-id",
			ClientSecret:  "test-google-ultra-client-secret",
			ClientVersion: "custom-ultra/9.9.9",
		},
	}
}

func TestGoogleUltraExecutor_ExecuteStreamHeadersPayloadAndBarrier(t *testing.T) {
	var gotPath string
	var gotQuery string
	var gotHeaders http.Header
	var gotBody []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotHeaders = r.Header.Clone()
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`data: {"event_type":"step.delta","delta":{"type":"text","text":"hello ultra"}}` + "\n\n"))
		_, _ = w.Write([]byte(`data: {"event_type":"interaction.completed","interaction":{"id":"int_1","status":"completed","model":"gemini-4-hydrogen","usage":{"total_input_tokens":10,"total_output_tokens":5,"total_tokens":15}}}` + "\n\n"))
	}))
	defer srv.Close()

	cfg := &config.Config{
		GoogleUltra: config.GoogleUltraConfig{
			ClientID:      "test-google-ultra-client-id",
			ClientSecret:  "test-google-ultra-client-secret",
			ClientVersion: "custom-ultra/9.9.9",
		},
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{
				{
					Models: []config.PayloadModelRule{{Name: "gemini-4-hydrogen", Protocol: "interactions"}},
					Params: map[string]any{"generation_config.temperature": 0.25},
				},
			},
			Filter: []config.PayloadFilterRule{
				{
					Models: []config.PayloadModelRule{{Name: "gemini-4-hydrogen", Protocol: "interactions"}},
					Params: []string{"generation_config.top_p"},
				},
			},
		},
	}
	exec := NewGoogleUltraExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:       "google-ultra-test.json",
		Provider: constant.GoogleUltra,
		Attributes: map[string]string{
			"base_url":                 srv.URL,
			"header:X-Goog-Api-Key":    "must-be-stripped",
			"header:X-Goog-Api-Client": "must-be-stripped",
			"header:DPoP":              "must-be-stripped",
			"header:Api-Revision":      "1999-01-01",
			"header:User-Agent":        "custom-ua/1.0",
			"header:X-Trace":           "keep-me",
		},
		Metadata: map[string]any{
			"access_token": "ultra-access-token",
		},
	}

	reqPayload := []byte(`{"model":"gemini-4-hydrogen","stream":true,"service_tier":"priority","store":true,"input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]}],"generation_config":{"temperature":0.9,"top_p":0.8}}`)
	streamRes, err := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-4-hydrogen",
		Payload: reqPayload,
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatInteractions,
		Headers: http.Header{
			"X-Goog-User-Project": []string{"must-be-stripped"},
		},
	})
	if err != nil {
		t.Fatalf("ExecuteStream failed: %v", err)
	}
	var collected []string
	for chunk := range streamRes.Chunks {
		if chunk.Err != nil {
			t.Fatalf("unexpected chunk error: %v", chunk.Err)
		}
		collected = append(collected, string(chunk.Payload))
	}
	if !strings.Contains(strings.Join(collected, ""), "hello ultra") {
		t.Fatalf("stream output missing hello ultra: %v", collected)
	}

	if gotPath != "/v1beta/interactions:createPerUserQuota" {
		t.Fatalf("path = %q, want /v1beta/interactions:createPerUserQuota", gotPath)
	}
	if gotQuery != "" {
		t.Fatalf("query = %q, want empty (no ?alt=sse)", gotQuery)
	}
	if gotHeaders.Get("Authorization") != "Bearer ultra-access-token" {
		t.Fatalf("Authorization = %q, want Bearer ultra-access-token", gotHeaders.Get("Authorization"))
	}
	if gotHeaders.Get("Api-Revision") != "2026-05-20" {
		t.Fatalf("Api-Revision = %q, want 2026-05-20", gotHeaders.Get("Api-Revision"))
	}
	if gotHeaders.Get("User-Agent") != "custom-ultra/9.9.9" {
		t.Fatalf("User-Agent = %q, want custom-ultra/9.9.9", gotHeaders.Get("User-Agent"))
	}
	if got := gotHeaders.Get("x-goog-api-client"); got != "" {
		t.Fatalf("x-goog-api-client = %q, want empty", got)
	}
	if gotHeaders.Get("X-Goog-Api-Key") != "" || gotHeaders.Get("X-Goog-User-Project") != "" || gotHeaders.Get("DPoP") != "" {
		t.Fatalf("forbidden headers leaked: api-key=%q user-project=%q dpop=%q", gotHeaders.Get("X-Goog-Api-Key"), gotHeaders.Get("X-Goog-User-Project"), gotHeaders.Get("DPoP"))
	}
	if gotHeaders.Get("X-Trace") != "keep-me" {
		t.Fatalf("X-Trace = %q, want keep-me", gotHeaders.Get("X-Trace"))
	}

	if ojson.GetBytesNoCopy(gotBody, "service_tier").Exists() {
		t.Fatalf("service_tier should be stripped for google-ultra: %s", string(gotBody))
	}
	if ojson.GetBytesNoCopy(gotBody, "store").Bool() {
		t.Fatalf("store should be false: %s", string(gotBody))
	}
	if !ojson.GetBytesNoCopy(gotBody, "stream").Bool() {
		t.Fatalf("stream should be true: %s", string(gotBody))
	}
	if temp := ojson.GetBytesNoCopy(gotBody, "generation_config.temperature").Float(); temp != 0.25 {
		t.Fatalf("payload override barrier failed: temperature = %v, want 0.25", temp)
	}
	if ojson.GetBytesNoCopy(gotBody, "generation_config.top_p").Exists() {
		t.Fatalf("payload filter barrier failed: top_p still present: %s", string(gotBody))
	}
}

func TestGoogleUltraExecutor_ParseRefreshesInAndCountTokens(t *testing.T) {
	d := parseGoogleUltraRefreshesIn([]byte("You have reached today's AI Ultra limit for gemini-4-hydrogen. It refreshes in 2 hours, 15 minutes and 30 seconds."))
	want := 2*time.Hour + 15*time.Minute + 30*time.Second
	if d == nil || *d != want {
		t.Fatalf("parseGoogleUltraRefreshesIn = %v, want %v", d, want)
	}

	exec := NewGoogleUltraExecutor(&config.Config{})
	_, err := exec.CountTokens(context.Background(), nil, cliproxyexecutor.Request{Model: "gemini-4-hydrogen"}, cliproxyexecutor.Options{})
	if err == nil || statusCodeFromTestErr(err) != http.StatusNotImplemented {
		t.Fatalf("CountTokens err = %v, want 501", err)
	}
}

func TestGoogleUltraExecutor_ExecuteNonStreamOpenAI(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if ojson.GetBytesNoCopy(body, "stream").Bool() {
			t.Errorf("non-stream Execute sent stream=true")
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":     "int_nonstream",
			"status": "completed",
			"model":  "gemini-4-hydrogen",
			"steps": []map[string]any{
				{
					"type": "model_output",
					"content": []map[string]any{
						{"type": "text", "text": "nonstream ok"},
					},
				},
			},
			"usage": map[string]any{
				"total_input_tokens":  4,
				"total_output_tokens": 2,
				"total_tokens":        6,
			},
		})
	}))
	defer srv.Close()

	exec := NewGoogleUltraExecutor(testGoogleUltraExecutorConfig())
	auth := &cliproxyauth.Auth{
		ID:         "gu-1",
		Provider:   constant.GoogleUltra,
		Attributes: map[string]string{"base_url": srv.URL},
		Metadata:   map[string]any{"access_token": "tok-1"},
	}
	resp, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-4-hydrogen",
		Payload: []byte(`{"model":"gemini-4-hydrogen","messages":[{"role":"user","content":"hi"}]}`),
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatOpenAI,
	})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if gotContent := ojson.GetBytesNoCopy(resp.Payload, "choices.0.message.content").String(); gotContent != "nonstream ok" {
		t.Fatalf("choices[0].message.content = %q, want nonstream ok (payload=%s)", gotContent, string(resp.Payload))
	}
}

func TestGoogleUltraExecutor_StreamTruncationFailedStatusAndCRLFSSEFallback(t *testing.T) {
	t.Run("truncated_stream_errors", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`data: {"event_type":"step.delta","delta":{"type":"text","text":"partial"}}` + "\n\n"))
		}))
		defer srv.Close()

		exec := NewGoogleUltraExecutor(testGoogleUltraExecutorConfig())
		auth := &cliproxyauth.Auth{
			ID:         "gu-trunc",
			Provider:   constant.GoogleUltra,
			Attributes: map[string]string{"base_url": srv.URL},
			Metadata:   map[string]any{"access_token": "tok-1"},
		}
		res, err := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-hydrogen",
			Payload: []byte(`{"model":"gemini-4-hydrogen","messages":[{"role":"user","content":"hi"}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
		if err != nil {
			t.Fatalf("ExecuteStream open failed: %v", err)
		}
		var sawErr error
		for ch := range res.Chunks {
			if ch.Err != nil {
				sawErr = ch.Err
			}
		}
		if sawErr == nil || !strings.Contains(sawErr.Error(), "terminal event") {
			t.Fatalf("expected truncated stream error, got %v", sawErr)
		}
	})

	t.Run("nonstream_failed_status_rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"int_fail","status":"failed","model":"gemini-4-hydrogen"}`))
		}))
		defer srv.Close()

		exec := NewGoogleUltraExecutor(testGoogleUltraExecutorConfig())
		auth := &cliproxyauth.Auth{
			ID:         "gu-fail",
			Provider:   constant.GoogleUltra,
			Attributes: map[string]string{"base_url": srv.URL},
			Metadata:   map[string]any{"access_token": "tok-1"},
		}
		_, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-hydrogen",
			Payload: []byte(`{"model":"gemini-4-hydrogen","messages":[{"role":"user","content":"hi"}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
		if err == nil || !strings.Contains(err.Error(), "status: failed") {
			t.Fatalf("expected failed status error, got %v", err)
		}
	})

	t.Run("nonstream_crlf_sse_fallback_preserves_deltas", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(`data: {"event_type":"step.delta","delta":{"type":"text","text":"hello crlf"}}` + "\r\n\r\n"))
			_, _ = w.Write([]byte(`data: {"event_type":"interaction.complete","interaction":{"id":"int_sse","status":"completed","model":"gemini-4-hydrogen"}}` + "\r\n\r\n"))
		}))
		defer srv.Close()

		exec := NewGoogleUltraExecutor(testGoogleUltraExecutorConfig())
		auth := &cliproxyauth.Auth{
			ID:         "gu-sse",
			Provider:   constant.GoogleUltra,
			Attributes: map[string]string{"base_url": srv.URL},
			Metadata:   map[string]any{"access_token": "tok-1"},
		}
		resp, err := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-hydrogen",
			Payload: []byte(`{"model":"gemini-4-hydrogen","messages":[{"role":"user","content":"hi"}]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
		if err != nil {
			t.Fatalf("Execute SSE fallback failed: %v", err)
		}
		if got := ojson.GetBytesNoCopy(resp.Payload, "choices.0.message.content").String(); got != "hello crlf" {
			t.Fatalf("SSE fallback content = %q, want hello crlf", got)
		}
	})

	t.Run("stream_error_preserves_grpc_status_mapping", func(t *testing.T) {
		err := checkGoogleUltraInteractionsStreamError([]byte(`{"event_type":"error","error":{"code":"UNAVAILABLE","message":"backend busy"}}`))
		if err == nil || statusCodeFromTestErr(err) != http.StatusServiceUnavailable || !strings.Contains(err.Error(), "UNAVAILABLE") {
			t.Fatalf("stream UNAVAILABLE err = %v (status=%d), want 503 with UNAVAILABLE", err, statusCodeFromTestErr(err))
		}
	})
}

func TestGoogleUltraExecutor_DisabledWhenUnconfigured(t *testing.T) {
	exec := NewGoogleUltraExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "gu-disabled",
		Provider: constant.GoogleUltra,
		Metadata: map[string]any{"access_token": "tok-1", "refresh_token": "ref-1"},
	}
	req := cliproxyexecutor.Request{
		Model:   "gemini-4-hydrogen",
		Payload: []byte(`{"model":"gemini-4-hydrogen","messages":[{"role":"user","content":"hi"}]}`),
	}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI}

	if _, err := exec.Execute(context.Background(), auth, req, opts); err == nil || statusCodeFromTestErr(err) != http.StatusServiceUnavailable || !strings.Contains(err.Error(), googleultra.ConfigKeyClientID) {
		t.Fatalf("Execute unconfigured err = %v (status=%d), want 503 mentioning %s", err, statusCodeFromTestErr(err), googleultra.ConfigKeyClientID)
	}
	if _, err := exec.ExecuteStream(context.Background(), auth, req, opts); err == nil || statusCodeFromTestErr(err) != http.StatusServiceUnavailable || !strings.Contains(err.Error(), googleultra.ConfigKeyClientSecret) {
		t.Fatalf("ExecuteStream unconfigured err = %v (status=%d), want 503 mentioning %s", err, statusCodeFromTestErr(err), googleultra.ConfigKeyClientSecret)
	}
	if _, err := exec.Refresh(context.Background(), auth); err == nil || statusCodeFromTestErr(err) != http.StatusServiceUnavailable || !strings.Contains(err.Error(), googleultra.ConfigKeyClientVersion) {
		t.Fatalf("Refresh unconfigured err = %v (status=%d), want 503 mentioning %s", err, statusCodeFromTestErr(err), googleultra.ConfigKeyClientVersion)
	}
	httpReq, _ := http.NewRequest(http.MethodPost, "https://example.test", nil)
	if err := exec.PrepareRequest(httpReq, auth); err == nil || statusCodeFromTestErr(err) != http.StatusServiceUnavailable {
		t.Fatalf("PrepareRequest unconfigured err = %v (status=%d), want 503", err, statusCodeFromTestErr(err))
	}
}

func TestGoogleUltraExecutor_PrepareRequestRequiresAccessToken(t *testing.T) {
	exec := NewGoogleUltraExecutor(testGoogleUltraExecutorConfig())
	auth := &cliproxyauth.Auth{ID: "gu-no-token", Provider: constant.GoogleUltra}
	httpReq, _ := http.NewRequest(http.MethodPost, "https://example.test", nil)
	if err := exec.PrepareRequest(httpReq, auth); err == nil || statusCodeFromTestErr(err) != http.StatusUnauthorized {
		t.Fatalf("PrepareRequest without token err = %v (status=%d), want 401", err, statusCodeFromTestErr(err))
	}
	if got := httpReq.Header.Get("Authorization"); got != "" {
		t.Fatalf("Authorization = %q, want empty", got)
	}
}

func TestGoogleUltraExecutor_RefreshMissingDPoPAndURLNormalization(t *testing.T) {
	exec := NewGoogleUltraExecutor(testGoogleUltraExecutorConfig())
	auth := &cliproxyauth.Auth{
		ID:       "gu-unbound",
		Provider: constant.GoogleUltra,
		Metadata: map[string]any{
			"refresh_token": "ref-only",
		},
	}
	_, err := exec.Refresh(context.Background(), auth)
	if err == nil || !strings.Contains(err.Error(), "invalid_grant") || statusCodeFromTestErr(err) != http.StatusUnauthorized {
		t.Fatalf("Refresh without DPoP err = %v, want 401 invalid_grant", err)
	}

	if got := resolveGoogleUltraInteractionsURL(nil); got != googleultra.DefaultAPIBaseURL+"/v1beta/interactions:createPerUserQuota" {
		t.Fatalf("default URL = %q", got)
	}
	withV1Beta := &cliproxyauth.Auth{Attributes: map[string]string{"base_url": "https://example.test/v1beta/"}}
	if got := resolveGoogleUltraInteractionsURL(withV1Beta); got != "https://example.test/v1beta/interactions:createPerUserQuota" {
		t.Fatalf("v1beta URL = %q", got)
	}
}

func TestGoogleUltraExecutor_RefreshDoesNotMutateOriginalStorage(t *testing.T) {
	_, jwk, err := googleultra.GenerateDPoPKey()
	if err != nil {
		t.Fatalf("GenerateDPoPKey failed: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("DPoP-Nonce", "new-nonce-99")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "fresh-access",
			"refresh_token": "fresh-refresh",
			"token_type":    "Bearer",
			"expires_in":    3600,
		})
	}))
	defer srv.Close()

	origStorage := &googleultra.GoogleUltraTokenStorage{
		AccessToken:  "orig-access",
		RefreshToken: "orig-refresh",
		DPoP: &googleultra.DPoPConfig{
			JWK:   jwk,
			Nonce: "orig-nonce",
		},
	}
	auth := &cliproxyauth.Auth{
		ID:       "gu-iso",
		Provider: constant.GoogleUltra,
		Storage:  origStorage,
		Metadata: map[string]any{
			"access_token":  "orig-access",
			"refresh_token": "orig-refresh",
			"dpop":          googleultra.DPoPToMetadataMap(&googleultra.DPoPConfig{JWK: jwk, Nonce: "orig-nonce"}),
		},
	}

	exec := NewGoogleUltraExecutor(testGoogleUltraExecutorConfig())
	exec.tokenURL = srv.URL
	updated, err := exec.Refresh(context.Background(), auth)
	if err != nil {
		t.Fatalf("Refresh failed: %v", err)
	}
	if origStorage.AccessToken != "orig-access" || origStorage.RefreshToken != "orig-refresh" || origStorage.DPoP.Nonce != "orig-nonce" {
		t.Fatalf("original storage was mutated: %+v (dpop=%+v)", origStorage, origStorage.DPoP)
	}
	nextStorage, ok := updated.Storage.(*googleultra.GoogleUltraTokenStorage)
	if !ok || nextStorage == nil || nextStorage == origStorage {
		t.Fatalf("updated storage must be a distinct instance, got %T (%p vs %p)", updated.Storage, nextStorage, origStorage)
	}
	if nextStorage.AccessToken != "fresh-access" || nextStorage.DPoP.Nonce != "new-nonce-99" {
		t.Fatalf("updated storage mismatch: %+v (dpop=%+v)", nextStorage, nextStorage.DPoP)
	}
}

func TestGoogleUltraExecutor_ResponsesThoughtSignatureRoundTripAndXHigh(t *testing.T) {
	const geminiSig = "ErUDCrIDCAISrQMBEU0yD9ECvDhSY1DQJNUGafArdfd2mDfO8VQq7XjLx/91zESuo0QPSdkRFWkLeVIocSQmQULonYMOJcs6XDLV2LTRC9myb3MCCP9CUoWbEeqhAvXKTScyS3nwBDDVJYuDDbY3YvR4V86T/DnU3qufpaVZ3wQOiJVyBVZ515dYTN+XGq7SuUc3RpfAqVU06jgxaCM0WKV4Df5mGMJWb25e/aFG2Jc7upSqpf3n6aElj+4c/eWr4GdKd0TUIElXBZ0HEN/vNcWzD3F0S4MeVbk1LDakL6HG6oyaSS2gocxYNYxqm9mdMHaXYa4mIYqWqmqBEnbgcHp8H4fgqBxc3Cx8C3otV8IarO5OALaVDA3NaXB1zjLet1587kEpkCNr9OvrYOES2nCl/i4EgbPK01nlXo+Wwm5jsZU5nEG4/Z0bErzqC5TKwOsqpJ7afL2sPWI0IGrXhXL+QCumWCS5iUtwybSkL7CYSk9GC+iY+ev6FAmC4V5JEc4OaWOc9+m/29LniN/iPTSxtUQSZT94pUa3/irIIdH7ReAS3cpeM6OTvumR1PwNxXx3XM1mEGc="

	var capturedBodies [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		capturedBodies = append(capturedBodies, body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if len(capturedBodies) == 1 {
			_, _ = w.Write([]byte(`data: {"event_type":"interaction.created","interaction":{"id":"int_turn1","model":"gemini-4-neon"}}` + "\n\n"))
			_, _ = w.Write([]byte(`data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","content":{"type":"text","text":"need title"}}}` + "\n\n"))
			_, _ = w.Write([]byte(`data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"` + geminiSig + `"}}` + "\n\n"))
			_, _ = w.Write([]byte(`data: {"event_type":"step.start","index":1,"step":{"id":"call_1","type":"function_call","name":"title","arguments":{"title":"Repo Overview"}}}` + "\n\n"))
			_, _ = w.Write([]byte(`data: {"event_type":"step.stop","index":1}` + "\n\n"))
			_, _ = w.Write([]byte(`data: {"event_type":"interaction.completed","interaction":{"id":"int_turn1","status":"requires_action","model":"gemini-4-neon"}}` + "\n\n"))
			return
		}
		_, _ = w.Write([]byte(`data: {"event_type":"step.start","index":0,"step":{"type":"model_output"}}` + "\n\n"))
		_, _ = w.Write([]byte(`data: {"event_type":"step.delta","index":0,"delta":{"type":"text","text":"Done."}}` + "\n\n"))
		_, _ = w.Write([]byte(`data: {"event_type":"step.stop","index":0}` + "\n\n"))
		_, _ = w.Write([]byte(`data: {"event_type":"interaction.completed","interaction":{"id":"int_turn2","status":"completed","model":"gemini-4-neon"}}` + "\n\n"))
	}))
	defer srv.Close()

	exec := NewGoogleUltraExecutor(testGoogleUltraExecutorConfig())
	auth := &cliproxyauth.Auth{
		ID:         "gu-neon-rt",
		Provider:   constant.GoogleUltra,
		Attributes: map[string]string{"base_url": srv.URL},
		Metadata:   map[string]any{"access_token": "tok-rt"},
	}

	// Turn 1: OpenAI Responses request with xhigh reasoning effort.
	turn1Req := []byte(`{"model":"gemini-4-neon","stream":true,"store":false,"include":["reasoning.encrypted_content"],"reasoning":{"effort":"xhigh","summary":"auto"},"tools":[{"type":"function","name":"title","parameters":{"type":"object","properties":{"title":{"type":"string"}}}}],"input":[{"role":"user","content":[{"type":"input_text","text":"what is this repo?"}]}]}`)
	stream1, errStream1 := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-4-neon",
		Payload: turn1Req,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: turn1Req,
	})
	if errStream1 != nil {
		t.Fatalf("Turn 1 ExecuteStream failed: %v", errStream1)
	}
	var turn1ReasoningDone []byte
	var turn1CompletedOutput []byte
	for chunk := range stream1.Chunks {
		if chunk.Err != nil {
			t.Fatalf("Turn 1 chunk error: %v", chunk.Err)
		}
		raw := string(chunk.Payload)
		if idx := strings.Index(raw, "data: "); idx >= 0 {
			dataLine := strings.TrimSpace(raw[idx+len("data: "):])
			switch ojson.Get(dataLine, "type").String() {
			case "response.output_item.done":
				if ojson.Get(dataLine, "item.type").String() == "reasoning" {
					turn1ReasoningDone = []byte(dataLine)
				}
			case "response.completed":
				if outNode := ojson.Get(dataLine, "response.output"); outNode.Exists() && outNode.IsArray() {
					turn1CompletedOutput = []byte(outNode.Raw)
				}
			}
		}
	}
	if len(capturedBodies) != 1 {
		t.Fatalf("capturedBodies len = %d, want 1", len(capturedBodies))
	}
	if got := ojson.GetBytesNoCopy(capturedBodies[0], "generation_config.thinking_level").String(); got != "xhigh" {
		t.Fatalf("Turn 1 thinking_level = %q, want xhigh. Body: %s", got, string(capturedBodies[0]))
	}
	gotSig := ojson.GetBytesNoCopy(turn1ReasoningDone, "item.encrypted_content").String()
	if gotSig != geminiSig {
		t.Fatalf("Turn 1 reasoning output_item.done encrypted_content = %q, want geminiSig. Payload: %s", gotSig, string(turn1ReasoningDone))
	}
	if len(turn1CompletedOutput) == 0 {
		t.Fatalf("Turn 1 missing response.completed output")
	}

	// Turn 2: Replay Turn 1's actual response.completed output verbatim followed by function_call_output.
	turn2Doc := ojson.NewDocString(`{"model":"gemini-4-neon","stream":true,"store":false,"include":["reasoning.encrypted_content"],"reasoning":{"effort":"xhigh","summary":"auto"},"tools":[{"type":"function","name":"title","parameters":{"type":"object","properties":{"title":{"type":"string"}}}}],"input":[{"role":"user","content":[{"type":"input_text","text":"what is this repo?"}]}]}`)
	for _, outItem := range ojson.ParseBytes(turn1CompletedOutput).Array() {
		_ = turn2Doc.SetRaw("input.-1", outItem.Raw)
	}
	_ = turn2Doc.SetRaw("input.-1", `{"type":"function_call_output","call_id":"call_1","output":"ok"}`)
	turn2Req := turn2Doc.Bytes()
	stream2, errStream2 := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-4-neon",
		Payload: turn2Req,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: turn2Req,
	})
	if errStream2 != nil {
		t.Fatalf("Turn 2 ExecuteStream failed: %v", errStream2)
	}
	for chunk := range stream2.Chunks {
		if chunk.Err != nil {
			t.Fatalf("Turn 2 chunk error: %v", chunk.Err)
		}
	}
	if len(capturedBodies) != 2 {
		t.Fatalf("capturedBodies len = %d, want 2", len(capturedBodies))
	}
	turn2Body := capturedBodies[1]
	if got := ojson.GetBytesNoCopy(turn2Body, "input.1.type").String(); got != "thought" {
		t.Fatalf("Turn 2 input.1.type = %q, want thought. Body: %s", got, string(turn2Body))
	}
	if got := ojson.GetBytesNoCopy(turn2Body, "input.1.signature").String(); got != geminiSig {
		t.Fatalf("Turn 2 input.1.signature mismatch. Body: %s", string(turn2Body))
	}
	if got := ojson.GetBytesNoCopy(turn2Body, "input.1.summary.0.text").String(); got != "need title" {
		t.Fatalf("Turn 2 input.1.summary.0.text = %q, want need title. Body: %s", got, string(turn2Body))
	}
	if ojson.GetBytesNoCopy(turn2Body, "input.1.content").Exists() || ojson.GetBytesNoCopy(turn2Body, "input.1.signature_type").Exists() {
		t.Fatalf("Turn 2 thought step must not include unsupported content or signature_type. Body: %s", string(turn2Body))
	}
	if got := ojson.GetBytesNoCopy(turn2Body, "input.2.type").String(); got != "function_call" {
		t.Fatalf("Turn 2 input.2.type = %q, want function_call. Body: %s", got, string(turn2Body))
	}
	if got := ojson.GetBytesNoCopy(turn2Body, "input.2.id").String(); got != "call_1" {
		t.Fatalf("Turn 2 input.2.id = %q, want call_1. Body: %s", got, string(turn2Body))
	}
}

func TestExtractGoogleUltraFinalInteractionFromSSE_PreservesThoughtSignature(t *testing.T) {
	const geminiSig1 = "ErUDCrIDCAISrQMBEU0yD9ECvDhSY1DQJNUGafArdfd2mDfO8VQq7XjLx/91zESuo0QPSdkRFWkLeVIocSQmQULonYMOJcs6XDLV2LTRC9myb3MCCP9CUoWbEeqhAvXKTScyS3nwBDDVJYuDDbY3YvR4V86T/DnU3qufpaVZ3wQOiJVyBVZ515dYTN+XGq7SuUc3RpfAqVU06jgxaCM0WKV4Df5mGMJWb25e/aFG2Jc7upSqpf3n6aElj+4c/eWr4GdKd0TUIElXBZ0HEN/vNcWzD3F0S4MeVbk1LDakL6HG6oyaSS2gocxYNYxqm9mdMHaXYa4mIYqWqmqBEnbgcHp8H4fgqBxc3Cx8C3otV8IarO5OALaVDA3NaXB1zjLet1587kEpkCNr9OvrYOES2nCl/i4EgbPK01nlXo+Wwm5jsZU5nEG4/Z0bErzqC5TKwOsqpJ7afL2sPWI0IGrXhXL+QCumWCS5iUtwybSkL7CYSk9GC+iY+ev6FAmC4V5JEc4OaWOc9+m/29LniN/iPTSxtUQSZT94pUa3/irIIdH7ReAS3cpeM6OTvumR1PwNxXx3XM1mEGc="
	const geminiSig2 = "ErUDCrIDCAISrQMBEU0yD9ECvDhSY1DQJNUGafArdfd2mDfO8VQq7XjLx/91zESuo0QPSdkRFWkLeVIocSQmQULonYMOJcs6XDLV2LTRC9myb3MCCP9CUoWbEeqhAvXKTScyS3nwBDDVJYuDDbY3YvR4V86T/DnU3qufpaVZ3wQOiJVyBVZ515dYTN+XGq7SuUc3RpfAqVU06jgxaCM0WKV4Df5mGMJWb25e/aFG2Jc7upSqpf3n6aElj+4c/eWr4GdKd0TUIElXBZ0HEN/vNcWzD3F0S4MeVbk1LDakL6HG6oyaSS2gocxYNYxqm9mdMHaXYa4mIYqWqmqBEnbgcHp8H4fgqBxc3Cx8C3otV8IarO5OALaVDA3NaXB1zjLet1587kEpkCNr9OvrYOES2nCl/i4EgbPK01nlXo+Wwm5jsZU5nEG4/Z0bErzqC5TKwOsqpJ7afL2sPWI0IGrXhXL+QCumWCS5iUtwybSkL7CYSk9GC+iY+ev6FAmC4V5JEc4OaWOc9+m/29LniN/iPTSxtUQSZT94pUa3/irIIdH7ReAS3cpeM6OTvumR1PwNxXx3XM1mEGd="
	sse := []byte(
		`data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","content":{"type":"text","text":"plan 1"}}}` + "\n\n" +
			`data: {"event_type":"step.stop","index":0,"step":{"type":"thought","signature":"` + geminiSig1 + `"}}` + "\n\n" +
			`data: {"event_type":"step.start","index":1,"step":{"id":"call_1","type":"function_call","name":"title","arguments":{"title":"Hi"}}}` + "\n\n" +
			`data: {"event_type":"step.delta","index":2,"delta":{"type":"thought_summary","text":"plan 2"}}` + "\n\n" +
			`data: {"event_type":"step.delta","index":2,"delta":{"type":"thought_signature","signature":"` + geminiSig2 + `"}}` + "\n\n" +
			`data: {"event_type":"interaction.completed","interaction":{"id":"int_sse_sig","status":"requires_action","model":"gemini-4-neon"}}` + "\n\n",
	)
	got, errExtract := extractGoogleUltraFinalInteractionFromSSE(sse)
	if errExtract != nil {
		t.Fatalf("extractGoogleUltraFinalInteractionFromSSE failed: %v", errExtract)
	}
	if gotLen := ojson.GetBytesNoCopy(got, "steps.#").Int(); gotLen != 3 {
		t.Fatalf("steps len = %d, want 3. Payload: %s", gotLen, string(got))
	}
	if gotSig := ojson.GetBytesNoCopy(got, "steps.0.signature").String(); gotSig != geminiSig1 {
		t.Fatalf("steps.0.signature mismatch. Payload: %s", string(got))
	}
	if gotSummary := ojson.GetBytesNoCopy(got, "steps.0.summary.0.text").String(); gotSummary != "plan 1" {
		t.Fatalf("steps.0.summary.0.text = %q, want plan 1. Payload: %s", gotSummary, string(got))
	}
	if gotType := ojson.GetBytesNoCopy(got, "steps.1.type").String(); gotType != "function_call" {
		t.Fatalf("steps.1.type = %q, want function_call. Payload: %s", gotType, string(got))
	}
	if gotSig := ojson.GetBytesNoCopy(got, "steps.2.signature").String(); gotSig != geminiSig2 {
		t.Fatalf("steps.2.signature mismatch. Payload: %s", string(got))
	}
	if gotSummary := ojson.GetBytesNoCopy(got, "steps.2.summary.0.text").String(); gotSummary != "plan 2" {
		t.Fatalf("steps.2.summary.0.text = %q, want plan 2. Payload: %s", gotSummary, string(got))
	}

	// Verify function_call field merging on partial step.stop, delta thought_signature on function_call,
	// snapshot suffix completion on thought, and unindexed step reuse.
	sseEdge := []byte(
		`data: {"event_type":"step.delta","delta":{"type":"thought_summary","text":"plan"}}` + "\n\n" +
			`data: {"event_type":"step.delta","delta":{"type":"thought_signature","signature":"` + geminiSig1 + `"}}` + "\n\n" +
			`data: {"event_type":"step.stop","step":{"type":"thought","summary":[{"type":"text","text":"plan complete"}]}}` + "\n\n" +
			`data: {"event_type":"step.delta","delta":{"type":"text","text":"hello "}}` + "\n\n" +
			`data: {"event_type":"step.delta","delta":{"type":"text","text":"world"}}` + "\n\n" +
			`data: {"event_type":"step.start","step":{"id":"call_delta_sig","type":"function_call","name":"title","arguments":{"title":"Overview"}}}` + "\n\n" +
			`data: {"event_type":"step.delta","delta":{"type":"thought_signature","signature":"` + geminiSig2 + `"}}` + "\n\n" +
			`data: {"event_type":"step.stop"}` + "\n\n" +
			`data: {"event_type":"step.start","index":3,"step":{"id":"call_stop_sig","type":"function_call","name":"read","arguments":{"path":"README.md"}}}` + "\n\n" +
			`data: {"event_type":"step.stop","index":3,"step":{"signature":"` + geminiSig1 + `"}}` + "\n\n" +
			`data: {"event_type":"interaction.completed","interaction":{"id":"int_sse_edge","status":"requires_action","model":"gemini-4-neon"}}` + "\n\n",
	)
	gotEdge, errEdge := extractGoogleUltraFinalInteractionFromSSE(sseEdge)
	if errEdge != nil {
		t.Fatalf("extractGoogleUltraFinalInteractionFromSSE(edge) failed: %v", errEdge)
	}
	if gotLen := ojson.GetBytesNoCopy(gotEdge, "steps.#").Int(); gotLen != 4 {
		t.Fatalf("edge steps len = %d, want 4. Payload: %s", gotLen, string(gotEdge))
	}
	if gotSummary := ojson.GetBytesNoCopy(gotEdge, "steps.0.summary.0.text").String(); gotSummary != "plan complete" {
		t.Fatalf("edge steps.0.summary = %q, want plan complete. Payload: %s", gotSummary, string(gotEdge))
	}
	if gotSig := ojson.GetBytesNoCopy(gotEdge, "steps.0.signature").String(); gotSig != geminiSig1 {
		t.Fatalf("edge steps.0.signature mismatch. Payload: %s", string(gotEdge))
	}
	if gotText := ojson.GetBytesNoCopy(gotEdge, "steps.1.content.0.text").String(); gotText != "hello world" {
		t.Fatalf("edge steps.1 text = %q, want hello world. Payload: %s", gotText, string(gotEdge))
	}
	if gotName := ojson.GetBytesNoCopy(gotEdge, "steps.2.name").String(); gotName != "title" {
		t.Fatalf("edge steps.2.name = %q, want title. Payload: %s", gotName, string(gotEdge))
	}
	if gotArg := ojson.GetBytesNoCopy(gotEdge, "steps.2.arguments.title").String(); gotArg != "Overview" {
		t.Fatalf("edge steps.2.arguments.title = %q, want Overview. Payload: %s", gotArg, string(gotEdge))
	}
	if gotSig := ojson.GetBytesNoCopy(gotEdge, "steps.2.signature").String(); gotSig != geminiSig2 {
		t.Fatalf("edge steps.2.signature mismatch. Payload: %s", string(gotEdge))
	}
	if gotName := ojson.GetBytesNoCopy(gotEdge, "steps.3.name").String(); gotName != "read" {
		t.Fatalf("edge steps.3.name = %q, want read. Payload: %s", gotName, string(gotEdge))
	}
	if gotArg := ojson.GetBytesNoCopy(gotEdge, "steps.3.arguments.path").String(); gotArg != "README.md" {
		t.Fatalf("edge steps.3.arguments.path = %q, want README.md. Payload: %s", gotArg, string(gotEdge))
	}
	if gotSig := ojson.GetBytesNoCopy(gotEdge, "steps.3.signature").String(); gotSig != geminiSig1 {
		t.Fatalf("edge steps.3.signature mismatch. Payload: %s", string(gotEdge))
	}

	// Verify an unindexed thought_signature after a stopped model_output starts a new thought step
	// instead of being swallowed by the stopped model_output.
	sseAfterText := []byte(
		`data: {"event_type":"step.start","step":{"type":"model_output"}}` + "\n\n" +
			`data: {"event_type":"step.delta","delta":{"type":"text","text":"intro"}}` + "\n\n" +
			`data: {"event_type":"step.stop"}` + "\n\n" +
			`data: {"event_type":"step.delta","delta":{"type":"thought_signature","signature":"` + geminiSig1 + `"}}` + "\n\n" +
			`data: {"event_type":"step.start","step":{"id":"call_after","type":"function_call","name":"title","arguments":{"title":"Overview"}}}` + "\n\n" +
			`data: {"event_type":"interaction.completed","interaction":{"id":"int_after_text","status":"requires_action","model":"gemini-4-neon"}}` + "\n\n",
	)
	gotAfterText, errAfterText := extractGoogleUltraFinalInteractionFromSSE(sseAfterText)
	if errAfterText != nil {
		t.Fatalf("extractGoogleUltraFinalInteractionFromSSE(afterText) failed: %v", errAfterText)
	}
	if gotLen := ojson.GetBytesNoCopy(gotAfterText, "steps.#").Int(); gotLen != 3 {
		t.Fatalf("afterText steps len = %d, want 3 ([model_output, thought, function_call]). Payload: %s", gotLen, string(gotAfterText))
	}
	if gotType := ojson.GetBytesNoCopy(gotAfterText, "steps.1.type").String(); gotType != "thought" {
		t.Fatalf("afterText steps.1.type = %q, want thought. Payload: %s", gotType, string(gotAfterText))
	}
	if gotSig := ojson.GetBytesNoCopy(gotAfterText, "steps.1.signature").String(); gotSig != geminiSig1 {
		t.Fatalf("afterText steps.1.signature mismatch. Payload: %s", string(gotAfterText))
	}

	// Verify streamed thought signatures are merged into a non-empty interaction.completed.steps snapshot
	// when the terminal snapshot omits the signature (both on an unsigned thought step and when thought is omitted).
	ssePartialSnapshot := []byte(
		`data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","content":{"type":"text","text":"need dir"}}}` + "\n\n" +
			`data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"` + geminiSig1 + `"}}` + "\n\n" +
			`data: {"event_type":"step.start","index":1,"step":{"id":"call_1","type":"function_call","name":"list_dir","arguments":{"path":"/tmp"}}}` + "\n\n" +
			`data: {"event_type":"interaction.completed","interaction":{"id":"int_partial","status":"requires_action","model":"gemini-4-neon","steps":[{"type":"thought","summary":[{"type":"text","text":"need dir"}]},{"type":"function_call","id":"call_1","name":"list_dir","arguments":{"path":"/tmp"}}]}}` + "\n\n",
	)
	gotPartial, errPartial := extractGoogleUltraFinalInteractionFromSSE(ssePartialSnapshot)
	if errPartial != nil {
		t.Fatalf("extractGoogleUltraFinalInteractionFromSSE(partialSnapshot) failed: %v", errPartial)
	}
	if gotSig := ojson.GetBytesNoCopy(gotPartial, "steps.0.signature").String(); gotSig != geminiSig1 {
		t.Fatalf("partialSnapshot steps.0.signature = %q, want streamed signature merged into completed.steps. Payload: %s", gotSig, string(gotPartial))
	}

	sseOmittedThought := []byte(
		`data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"` + geminiSig2 + `"}}` + "\n\n" +
			`data: {"event_type":"step.start","index":1,"step":{"id":"call_2","type":"function_call","name":"list_dir","arguments":{"path":"/var"}}}` + "\n\n" +
			`data: {"event_type":"interaction.completed","interaction":{"id":"int_omitted_thought","status":"requires_action","model":"gemini-4-neon","steps":[{"type":"function_call","id":"call_2","name":"list_dir","arguments":{"path":"/var"}}]}}` + "\n\n",
	)
	gotOmitted, errOmitted := extractGoogleUltraFinalInteractionFromSSE(sseOmittedThought)
	if errOmitted != nil {
		t.Fatalf("extractGoogleUltraFinalInteractionFromSSE(omittedThought) failed: %v", errOmitted)
	}
	if gotType := ojson.GetBytesNoCopy(gotOmitted, "steps.0.type").String(); gotType != "thought" {
		t.Fatalf("omittedThought steps.0.type = %q, want thought inserted before call_2. Payload: %s", gotType, string(gotOmitted))
	}
	if gotSig := ojson.GetBytesNoCopy(gotOmitted, "steps.0.signature").String(); gotSig != geminiSig2 {
		t.Fatalf("omittedThought steps.0.signature mismatch. Payload: %s", string(gotOmitted))
	}
	if gotID := ojson.GetBytesNoCopy(gotOmitted, "steps.1.id").String(); gotID != "call_2" {
		t.Fatalf("omittedThought steps.1.id = %q, want call_2. Payload: %s", gotID, string(gotOmitted))
	}

	// Verify multi-call partial snapshot [callA, thoughtB(unsigned), callB] matches thoughtB to sigB
	// by following call_id and inserts omitted thoughtA(sigA) before callA (never assigning sigA to thoughtB).
	sseMultiPartial := []byte(
		`data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","text":"plan A"}}` + "\n\n" +
			`data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"` + geminiSig1 + `"}}` + "\n\n" +
			`data: {"event_type":"step.start","index":1,"step":{"id":"call_A","type":"function_call","name":"a","arguments":{}}}` + "\n\n" +
			`data: {"event_type":"step.delta","index":2,"delta":{"type":"thought_summary","text":"plan B"}}` + "\n\n" +
			`data: {"event_type":"step.delta","index":2,"delta":{"type":"thought_signature","signature":"` + geminiSig2 + `"}}` + "\n\n" +
			`data: {"event_type":"step.start","index":3,"step":{"id":"call_B","type":"function_call","name":"b","arguments":{}}}` + "\n\n" +
			`data: {"event_type":"interaction.completed","interaction":{"id":"int_multi_partial","status":"requires_action","model":"gemini-4-neon","steps":[{"type":"function_call","id":"call_A","name":"a","arguments":{}},{"type":"thought","summary":[{"type":"text","text":"plan B"}]},{"type":"function_call","id":"call_B","name":"b","arguments":{}}]}}` + "\n\n",
	)
	gotMulti, errMulti := extractGoogleUltraFinalInteractionFromSSE(sseMultiPartial)
	if errMulti != nil {
		t.Fatalf("extractGoogleUltraFinalInteractionFromSSE(multiPartial) failed: %v", errMulti)
	}
	if ojson.GetBytesNoCopy(gotMulti, "steps.#").Int() != 4 ||
		ojson.GetBytesNoCopy(gotMulti, "steps.0.signature").String() != geminiSig1 ||
		ojson.GetBytesNoCopy(gotMulti, "steps.1.id").String() != "call_A" ||
		ojson.GetBytesNoCopy(gotMulti, "steps.2.signature").String() != geminiSig2 ||
		ojson.GetBytesNoCopy(gotMulti, "steps.3.id").String() != "call_B" {
		t.Fatalf("multiPartial merged steps mismatch (want [thought(sig1), call_A, thought(sig2), call_B]). Payload: %s", string(gotMulti))
	}

	// Verify missing middle call_A in snapshot [thought("plan A"), call_B] still matches thought("plan A")
	// to sig1 by summary text and inserts thought("plan B", sig2) before call_B.
	sseMissingMiddleCall := []byte(
		`data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","text":"plan A"}}` + "\n\n" +
			`data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"` + geminiSig1 + `"}}` + "\n\n" +
			`data: {"event_type":"step.start","index":1,"step":{"id":"call_A","type":"function_call","name":"a","arguments":{}}}` + "\n\n" +
			`data: {"event_type":"step.delta","index":2,"delta":{"type":"thought_summary","text":"plan B"}}` + "\n\n" +
			`data: {"event_type":"step.delta","index":2,"delta":{"type":"thought_signature","signature":"` + geminiSig2 + `"}}` + "\n\n" +
			`data: {"event_type":"step.start","index":3,"step":{"id":"call_B","type":"function_call","name":"b","arguments":{}}}` + "\n\n" +
			`data: {"event_type":"interaction.completed","interaction":{"id":"int_missing_mid","status":"requires_action","model":"gemini-4-neon","steps":[{"type":"thought","summary":[{"type":"text","text":"plan A"}]},{"type":"function_call","id":"call_B","name":"b","arguments":{}}]}}` + "\n\n",
	)
	gotMissingMid, errMissingMid := extractGoogleUltraFinalInteractionFromSSE(sseMissingMiddleCall)
	if errMissingMid != nil {
		t.Fatalf("extractGoogleUltraFinalInteractionFromSSE(missingMid) failed: %v", errMissingMid)
	}
	if ojson.GetBytesNoCopy(gotMissingMid, "steps.#").Int() != 3 ||
		ojson.GetBytesNoCopy(gotMissingMid, "steps.0.summary.0.text").String() != "plan A" ||
		ojson.GetBytesNoCopy(gotMissingMid, "steps.0.signature").String() != geminiSig1 ||
		ojson.GetBytesNoCopy(gotMissingMid, "steps.1.signature").String() != geminiSig2 ||
		ojson.GetBytesNoCopy(gotMissingMid, "steps.2.id").String() != "call_B" {
		t.Fatalf("missingMid merged steps mismatch (want [thought(plan A, sig1), thought(plan B, sig2), call_B]). Payload: %s", string(gotMissingMid))
	}
}

func TestGoogleUltraExecutor_ChatCompletionsAndClaudeToolThoughtRoundTrip(t *testing.T) {
	geminiSig := signaturetest.GeminiTinkEnvelope(41)
	var capturedBodies [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		capturedBodies = append(capturedBodies, body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if len(capturedBodies)%2 == 1 {
			_, _ = w.Write([]byte(`data: {"event_type":"interaction.created","interaction":{"id":"","model":"gemini-4-neon"}}` + "\n\n"))
			_, _ = w.Write([]byte(`data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","content":{"type":"text","text":"need dir listing"}}}` + "\n\n"))
			_, _ = w.Write([]byte(`data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"` + geminiSig + `"}}` + "\n\n"))
			_, _ = w.Write([]byte(`data: {"event_type":"step.start","index":1,"step":{"id":"call_1","type":"function_call","name":"list_dir","arguments":{"path":"/tmp"}}}` + "\n\n"))
			_, _ = w.Write([]byte(`data: {"event_type":"step.stop","index":1}` + "\n\n"))
			_, _ = w.Write([]byte(`data: {"event_type":"interaction.completed","interaction":{"id":"","status":"requires_action","model":"gemini-4-neon"}}` + "\n\n"))
			return
		}
		_, _ = w.Write([]byte(`data: {"event_type":"step.start","index":0,"step":{"type":"model_output"}}` + "\n\n"))
		_, _ = w.Write([]byte(`data: {"event_type":"step.delta","index":0,"delta":{"type":"text","text":"Done."}}` + "\n\n"))
		_, _ = w.Write([]byte(`data: {"event_type":"step.stop","index":0}` + "\n\n"))
		_, _ = w.Write([]byte(`data: {"event_type":"interaction.completed","interaction":{"id":"","status":"completed","model":"gemini-4-neon"}}` + "\n\n"))
	}))
	defer srv.Close()

	exec := NewGoogleUltraExecutor(testGoogleUltraExecutorConfig())
	auth := &cliproxyauth.Auth{
		ID:         "gu-chat-claude-rt",
		Provider:   constant.GoogleUltra,
		Attributes: map[string]string{"base_url": srv.URL},
		Metadata:   map[string]any{"access_token": "tok-rt"},
	}

	// 1. OpenAI Chat Completions non-stream multi-turn round-trip through GoogleUltraExecutor.
	chatTurn1 := []byte(`{"model":"gemini-4-neon","messages":[{"role":"user","content":"list /tmp"}],"tools":[{"type":"function","function":{"name":"list_dir","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}]}`)
	chatResp1, errChat1 := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-4-neon",
		Payload: chatTurn1,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAI,
		OriginalRequest: chatTurn1,
	})
	if errChat1 != nil {
		t.Fatalf("Chat Turn 1 Execute error = %v", errChat1)
	}
	chatMsg := ojson.GetBytesNoCopy(chatResp1.Payload, "choices.0.message")
	if got := chatMsg.Get("tool_calls.0.extra_content.google.thought_signature").String(); got != geminiSig {
		t.Fatalf("Chat Turn 1 tool_calls.0 thought_signature = %q, want %q. Payload: %s", got, geminiSig, string(chatResp1.Payload))
	}
	chatTurn2 := []byte(`{"model":"gemini-4-neon","messages":[{"role":"user","content":"list /tmp"},` + chatMsg.Raw + `,{"role":"tool","tool_call_id":"call_1","content":"file1.txt"}],"tools":[{"type":"function","function":{"name":"list_dir","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}]}`)
	if _, errChat2 := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-4-neon",
		Payload: chatTurn2,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAI,
		OriginalRequest: chatTurn2,
	}); errChat2 != nil {
		t.Fatalf("Chat Turn 2 Execute error = %v", errChat2)
	}
	if len(capturedBodies) < 2 {
		t.Fatalf("expected 2 upstream requests for Chat round-trip, got %d", len(capturedBodies))
	}
	chatUp2 := capturedBodies[1]
	if got := ojson.GetBytesNoCopy(chatUp2, "input.1.type").String(); got != "thought" {
		t.Fatalf("Chat Turn 2 upstream input.1.type = %q, want thought. Body: %s", got, string(chatUp2))
	}
	if got := ojson.GetBytesNoCopy(chatUp2, "input.1.signature").String(); got != geminiSig {
		t.Fatalf("Chat Turn 2 upstream input.1.signature mismatch. Body: %s", string(chatUp2))
	}
	if got := ojson.GetBytesNoCopy(chatUp2, "input.2.type").String(); got != "function_call" {
		t.Fatalf("Chat Turn 2 upstream input.2.type = %q, want function_call. Body: %s", got, string(chatUp2))
	}

	// 2. Claude /v1/messages non-stream multi-turn round-trip through GoogleUltraExecutor.
	claudeTurn1 := []byte(`{"model":"gemini-4-neon","max_tokens":1024,"messages":[{"role":"user","content":"list /tmp"}],"tools":[{"name":"list_dir","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]}`)
	claudeResp1, errClaude1 := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-4-neon",
		Payload: claudeTurn1,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatClaude,
		OriginalRequest: claudeTurn1,
	})
	if errClaude1 != nil {
		t.Fatalf("Claude Turn 1 Execute error = %v", errClaude1)
	}
	if got := ojson.GetBytesNoCopy(claudeResp1.Payload, "content.0.type").String(); got != "thinking" {
		t.Fatalf("Claude Turn 1 content.0.type = %q, want thinking. Payload: %s", got, string(claudeResp1.Payload))
	}
	if got := ojson.GetBytesNoCopy(claudeResp1.Payload, "content.0.thinking").String(); got != "need dir listing" {
		t.Fatalf("Claude Turn 1 content.0.thinking = %q, want need dir listing. Payload: %s", got, string(claudeResp1.Payload))
	}
	if got := ojson.GetBytesNoCopy(claudeResp1.Payload, "content.0.signature").String(); got != geminiSig {
		t.Fatalf("Claude Turn 1 content.0.signature mismatch. Payload: %s", string(claudeResp1.Payload))
	}
	claudeTurn2 := []byte(`{"model":"gemini-4-neon","max_tokens":1024,"messages":[{"role":"user","content":"list /tmp"},{"role":"assistant","content":` + ojson.GetBytesNoCopy(claudeResp1.Payload, "content").Raw + `},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"file1.txt"}]}],"tools":[{"name":"list_dir","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]}`)
	if _, errClaude2 := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-4-neon",
		Payload: claudeTurn2,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatClaude,
		OriginalRequest: claudeTurn2,
	}); errClaude2 != nil {
		t.Fatalf("Claude Turn 2 Execute error = %v", errClaude2)
	}
	if len(capturedBodies) < 4 {
		t.Fatalf("expected 4 upstream requests total, got %d", len(capturedBodies))
	}
	claudeUp2 := capturedBodies[3]
	if got := ojson.GetBytesNoCopy(claudeUp2, "input.1.type").String(); got != "thought" {
		t.Fatalf("Claude Turn 2 upstream input.1.type = %q, want thought. Body: %s", got, string(claudeUp2))
	}
	if got := ojson.GetBytesNoCopy(claudeUp2, "input.1.signature").String(); got != geminiSig {
		t.Fatalf("Claude Turn 2 upstream input.1.signature mismatch. Body: %s", string(claudeUp2))
	}
	if got := ojson.GetBytesNoCopy(claudeUp2, "input.1.summary.0.text").String(); got != "need dir listing" {
		t.Fatalf("Claude Turn 2 upstream input.1.summary.0.text = %q, want need dir listing. Body: %s", got, string(claudeUp2))
	}
	if ojson.GetBytesNoCopy(claudeUp2, "input.1.content").Exists() {
		t.Fatalf("Claude Turn 2 upstream thought must not contain content field. Body: %s", string(claudeUp2))
	}
	if got := ojson.GetBytesNoCopy(claudeUp2, "input.2.type").String(); got != "function_call" {
		t.Fatalf("Claude Turn 2 upstream input.2.type = %q, want function_call. Body: %s", got, string(claudeUp2))
	}

	// 3. Responses /v1/responses non-stream round-trip: synthetic local response ID + empty assistant output_text
	// must not forward previous_interaction_id, must not emit empty model_output, and must allow local thought replay.
	respHeaders := http.Header{"Session_id": []string{"conv_ultra_replay_test"}}
	respMeta := map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller_ultra_test"}
	respTurn1 := []byte(`{"model":"gemini-4-neon","input":"list /tmp","tools":[{"type":"function","name":"list_dir","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}]}`)
	respOut1, errResp1 := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-4-neon",
		Payload: respTurn1,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: respTurn1,
		Headers:         respHeaders,
		Metadata:        respMeta,
	})
	if errResp1 != nil {
		t.Fatalf("Responses Turn 1 Execute error = %v", errResp1)
	}
	synthRespID := ojson.GetBytesNoCopy(respOut1.Payload, "id").String()
	if !strings.HasPrefix(synthRespID, "resp_local_") {
		t.Fatalf("Responses Turn 1 id = %q, want resp_local_*. Payload: %s", synthRespID, string(respOut1.Payload))
	}
	// Echo synthetic previous_response_id, empty assistant output_text message, and function_call WITHOUT reasoning
	// so GoogleUltraThoughtReplay must still restore the cached signature locally.
	respTurn2 := []byte(`{"model":"gemini-4-neon","previous_response_id":"` + synthRespID + `","input":["list /tmp",{"type":"message","role":"assistant","content":[{"type":"output_text","text":""}]},{"type":"function_call","call_id":"call_1","name":"list_dir","arguments":"{\"path\":\"/tmp\"}"},{"type":"function_call_output","call_id":"call_1","output":"file1.txt"}],"tools":[{"type":"function","name":"list_dir","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}]}`)
	if _, errResp2 := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-4-neon",
		Payload: respTurn2,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: respTurn2,
		Headers:         respHeaders,
		Metadata:        respMeta,
	}); errResp2 != nil {
		t.Fatalf("Responses Turn 2 Execute error = %v", errResp2)
	}
	if len(capturedBodies) < 6 {
		t.Fatalf("expected 6 upstream requests total, got %d", len(capturedBodies))
	}
	respUp2 := capturedBodies[5]
	if ojson.GetBytesNoCopy(respUp2, "previous_interaction_id").Exists() {
		t.Fatalf("Responses Turn 2 must not forward synthetic previous_response_id. Body: %s", string(respUp2))
	}
	if got := ojson.GetBytesNoCopy(respUp2, "input.1.type").String(); got != "thought" {
		t.Fatalf("Responses Turn 2 input.1.type = %q, want restored thought (empty assistant message dropped). Body: %s", got, string(respUp2))
	}
	if got := ojson.GetBytesNoCopy(respUp2, "input.1.signature").String(); got != geminiSig {
		t.Fatalf("Responses Turn 2 restored signature mismatch. Body: %s", string(respUp2))
	}
	if got := ojson.GetBytesNoCopy(respUp2, "input.2.type").String(); got != "function_call" {
		t.Fatalf("Responses Turn 2 input.2.type = %q, want function_call. Body: %s", got, string(respUp2))
	}
}

func statusCodeFromTestErr(err error) int {
	type statusCoder interface{ StatusCode() int }
	if sc, ok := err.(statusCoder); ok {
		return sc.StatusCode()
	}
	return 0
}

func TestGoogleUltraExecutorHomeOnlyNeedsAttribution(t *testing.T) {
	cfg := testGoogleUltraExecutorConfig()
	cfg.GoogleUltra.ClientID = ""
	cfg.GoogleUltra.ClientSecret = ""
	request := httptest.NewRequest(http.MethodPost, "https://example.invalid/", nil)
	auth := &cliproxyauth.Auth{Provider: "google-ultra", Metadata: map[string]any{"access_token": "fixture"}}
	executor := NewGoogleUltraExecutor(cfg)
	if err := executor.PrepareRequest(request, auth); err == nil {
		t.Fatal("standalone executor accepted missing client settings")
	}
	cfg.Home.Enabled = true
	if err := executor.PrepareRequest(request, auth); err != nil {
		t.Fatal(err)
	}
	if request.Header.Get("Authorization") != "Bearer fixture" || request.Header.Get("x-goog-api-client") != cfg.GoogleUltra.ClientVersion || request.Header.Get("DPoP") != "" {
		t.Fatal("incorrect execution headers on Home node")
	}
	cfg.GoogleUltra.ClientVersion = "bad\nversion"
	if err := executor.PrepareRequest(request, auth); err == nil {
		t.Fatal("Home executor accepted invalid client version")
	}
}
