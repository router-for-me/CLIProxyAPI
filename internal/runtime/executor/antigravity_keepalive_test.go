package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityKeepaliveBypassesFilterSSEUsageMetadata(t *testing.T) {
	t.Run("keepalive detector matches nested, flat, and request_id markers", func(t *testing.T) {
		cases := []struct {
			name string
			raw  string
			want bool
		}{
			{
				name: "nested prompt_cache_keep_alive true",
				raw:  `{"request":{"labels":{"prompt_cache_keep_alive":"true"},"contents":[]}}`,
				want: true,
			},
			{
				name: "flat prompt_cache_keep_alive true",
				raw:  `{"labels":{"prompt_cache_keep_alive":"true"},"contents":[]}`,
				want: true,
			},
			{
				name: "nested request_id keepalive marker",
				raw:  `{"request":{"labels":{"request_id":"traj-1-keepalive-3"},"contents":[]}}`,
				want: true,
			},
			{
				name: "flat request_id keepalive marker",
				raw:  `{"labels":{"request_id":"traj-1-keepalive-3"},"contents":[]}`,
				want: true,
			},
			{
				name: "normal request",
				raw:  `{"request":{"labels":{"prompt_cache_keep_alive":"false","request_id":"traj-1-3"},"contents":[]}}`,
				want: false,
			},
		}
		for _, tc := range cases {
			if got := isAntigravityPromptCacheKeepalivePayload([]byte(tc.raw)); got != tc.want {
				t.Errorf("%s: isAntigravityPromptCacheKeepalivePayload = %v, want %v", tc.name, got, tc.want)
			}
			if got := isAntigravityPromptCacheKeepaliveDoc(ojson.NewDocString(tc.raw)); got != tc.want {
				t.Errorf("%s: isAntigravityPromptCacheKeepaliveDoc = %v, want %v", tc.name, got, tc.want)
			}
		}
	})

	t.Run("bypasses FilterSSEUsageMetadata and treats client cancel after early usageMetadata as clean completion", func(t *testing.T) {
		releaseServer := make(chan struct{})
		defer close(releaseServer)

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			// Emit early usageMetadata without finishReason (exact upstream keepalive behavior).
			_, _ = fmt.Fprint(w, `data: {"response":{"usageMetadata":{"promptTokenCount":4096,"cachedContentTokenCount":4000,"totalTokenCount":4096}}}`+"\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			// Wait until client cancels context after seeing usageMetadata.
			select {
			case <-r.Context().Done():
			case <-releaseServer:
			}
		}))
		defer server.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := testAntigravityAuth(server.URL)
		auth.ID = t.Name()
		auth.Provider = "antigravity"
		auth.Metadata["project_id"] = "proj-keepalive"

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		payload := []byte(`{
			"requestType": "agent",
			"request": {
				"sessionId": "sess-keepalive-sse",
				"labels": {
					"prompt_cache_keep_alive": "true",
					"request_id": "traj-ka-keepalive-1"
				},
				"contents": [
					{"role": "user", "parts": [{"text": "initial prompt"}]},
					{"role": "model", "parts": [{"text": "initial reply"}]},
					{"role": "user", "parts": [{"text": "."}]}
				]
			}
		}`)

		res, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-hydrogen-high",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatAntigravity,
			Stream:       true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}

		sawUsage := false
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected error chunk on keepalive early cancel: %v", chunk.Err)
			}
			if len(chunk.Payload) == 0 {
				continue
			}
			body := string(chunk.Payload)
			if strings.Contains(body, "cpaUsageMetadata") {
				t.Fatalf("keepalive chunk had usageMetadata renamed to cpaUsageMetadata: %s", body)
			}
			if ojson.GetBytesNoCopy(chunk.Payload, "response.usageMetadata.promptTokenCount").Int() == 4096 ||
				ojson.GetBytesNoCopy(chunk.Payload, "usageMetadata.promptTokenCount").Int() == 4096 {
				sawUsage = true
				cancel()
			}
		}
		if !sawUsage {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				t.Fatal("timed out waiting for keepalive stream to forward early usageMetadata chunk")
			}
			t.Fatal("keepalive stream did not forward early usageMetadata chunk before completion")
		}
	})
}

func TestAntigravityKeepaliveDoesNotMutateEnvelopeOrReplay(t *testing.T) {
	const (
		model     = "gemini-4-carbon-high"
		sessionID = "sess-keepalive-replay-isolation"
	)
	sig := issue4959GeminiThoughtSignature()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"keepalive thought","thought":true,"thoughtSignature":%q},{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12}}}`+"\n\n", sig)
	}))
	defer server.Close()

	exec := NewAntigravityExecutor(&config.Config{})
	auth := testAntigravityAuth(server.URL)
	auth.ID = t.Name()
	auth.Provider = "antigravity"
	auth.Metadata["project_id"] = "proj-ka-replay"

	ctx := cache.WithSignatureCacheScope(context.Background(), antigravitySignatureCacheScope(auth))
	replayKey := testAntigravityScopedReplayKey(auth, "session:"+sessionID)
	cache.DeleteAntigravityReasoningReplayItem(model, replayKey)
	t.Cleanup(func() { cache.DeleteAntigravityReasoningReplayItem(model, replayKey) })

	payload := []byte(`{
		"requestType": "agent",
		"request": {
			"sessionId": "` + sessionID + `",
			"labels": {
				"prompt_cache_keep_alive": "true",
				"request_id": "traj-replay-keepalive-1"
			},
			"contents": [
				{"role": "user", "parts": [{"text": "."}]}
			]
		}
	}`)

	res, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
		Model:   model,
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatAntigravity,
		Stream:       true,
	})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	for chunk := range res.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream chunk error = %v", chunk.Err)
		}
	}

	if snap, ok := cache.GetAntigravityReasoningReplayItems(model, replayKey); ok || len(snap) != 0 {
		t.Fatalf("keepalive polluted reasoning replay cache: ok=%v entries=%d", ok, len(snap))
	}

	// Ensure no short cooldown was accidentally set on auth.
	if inCooldown, _, _ := antigravityIsInShortCooldownRequired(context.Background(), auth, model, time.Now()); inCooldown {
		t.Fatal("keepalive unexpectedly triggered short cooldown on auth")
	}
}

func TestAntigravityLCPKeepaliveMatchesNormalTurnSessionID(t *testing.T) {
	var mu sync.Mutex
	var capturedSessionIDs []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read request body: %v", errRead)
			return
		}
		mu.Lock()
		capturedSessionIDs = append(capturedSessionIDs, ojson.GetBytes(body, "request.sessionId").String())
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":80,"totalTokenCount":100}}}` + "\n\n"))
	}))
	defer server.Close()

	cfg := &config.Config{}
	selector := cliproxyauth.NewSessionAffinitySelectorWithConfig(cliproxyauth.SessionAffinityConfig{
		Fallback: &cliproxyauth.RoundRobinSelector{},
		TTL:      time.Hour,
	})
	defer selector.Stop()

	mgr := cliproxyauth.NewManager(nil, selector, nil)
	mgr.SetConfig(cfg)
	mgr.RegisterExecutor(NewAntigravityExecutor(cfg))

	auth := newRegisteredAntigravityAuth(server.URL, "auth-lcp-ka-sessid", "proj-lcp-ka-sessid", "rt-lcp-ka-sessid")
	if _, errReg := mgr.Register(context.Background(), auth); errReg != nil {
		t.Fatalf("register auth: %v", errReg)
	}

	const model = "gemini-4-carbon-high"
	registerAntigravityTestModels(t, auth.ID, model)
	// Normal turn without explicit sessionId -> bound via LCP.
	normalPayload := []byte(`{
		"requestType": "agent",
		"request": {
			"contents": [
				{"role": "user", "parts": [{"text": "inspect workspace"}]},
				{"role": "model", "parts": [{"text": "inspected workspace"}]},
				{"role": "user", "parts": [{"text": "apply patch"}]}
			]
		}
	}`)
	res1, err1 := mgr.ExecuteStream(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
		Model:   model,
		Payload: normalPayload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		ResponseFormat:  sdktranslator.FormatAntigravity,
		Stream:          true,
		OriginalRequest: normalPayload,
		Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-lcp-sessid"},
	})
	if err1 != nil {
		t.Fatalf("normal turn ExecuteStream() error = %v", err1)
	}
	for chunk := range res1.Chunks {
		if chunk.Err != nil {
			t.Fatalf("normal turn chunk error = %v", chunk.Err)
		}
	}

	// Keepalive ping trims tail to "." (fork-like suffix) with NO explicit sessionId.
	kaPayload := []byte(`{
		"requestType": "agent",
		"request": {
			"labels": {"prompt_cache_keep_alive": "true", "request_id": "traj-lcp-keepalive-1"},
			"contents": [
				{"role": "user", "parts": [{"text": "inspect workspace"}]},
				{"role": "model", "parts": [{"text": "inspected workspace"}]},
				{"role": "user", "parts": [{"text": "."}]}
			]
		}
	}`)
	resKA, errKA := mgr.ExecuteStream(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
		Model:   model,
		Payload: kaPayload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		ResponseFormat:  sdktranslator.FormatAntigravity,
		Stream:          true,
		OriginalRequest: kaPayload,
		Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-lcp-sessid"},
	})
	if errKA != nil {
		t.Fatalf("keepalive ExecuteStream() error = %v", errKA)
	}
	for chunk := range resKA.Chunks {
		if chunk.Err != nil {
			t.Fatalf("keepalive chunk error = %v", chunk.Err)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(capturedSessionIDs) != 2 {
		t.Fatalf("captured requests = %d, want 2", len(capturedSessionIDs))
	}
	if capturedSessionIDs[0] == "" || capturedSessionIDs[0] != capturedSessionIDs[1] {
		t.Fatalf("LCP keepalive request.sessionId mismatch: normal=%q keepalive=%q", capturedSessionIDs[0], capturedSessionIDs[1])
	}
}
