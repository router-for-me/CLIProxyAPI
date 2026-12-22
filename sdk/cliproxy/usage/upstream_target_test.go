package usage

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestUpstreamTargetTrackerHTTP(t *testing.T) {
	tests := []struct {
		name, rawURL, method, endpoint, origin string
	}{
		{"responses", "https://api.openai.com/v1/responses", "POST", "POST /v1/responses", "https://api.openai.com"},
		{"completions", "https://gateway.example:8443/custom/v1/chat/completions", "POST", "POST /custom/v1/chat/completions", "https://gateway.example:8443"},
		{"claude", "https://api.anthropic.com/v1/messages?beta=true", "POST", "POST /v1/messages", "https://api.anthropic.com"},
		{"gemini", "https://generativelanguage.googleapis.com/v1beta/models/gemini-4:generateContent?key=private-key", "POST", "POST /v1beta/models/gemini-4:generateContent", "https://generativelanguage.googleapis.com"},
		{"gemini SSE", "https://generativelanguage.googleapis.com/v1beta/models/gemini-4:streamGenerateContent?alt=sse&key=private-key", "POST", "POST /v1beta/models/gemini-4:streamGenerateContent", "https://generativelanguage.googleapis.com"},
		{"vertex", "https://aiplatform.googleapis.com/v1/projects/p/locations/global/publishers/google/models/m:generateContent", "POST", "POST /v1/projects/p/locations/global/publishers/google/models/m:generateContent", "https://aiplatform.googleapis.com"},
		{"antigravity", "https://cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse", "POST", "POST /v1internal:streamGenerateContent", "https://cloudcode-pa.googleapis.com"},
		{"userinfo and fragment", "https://user:secret@example.com:443/v1/x%2Fy?api_key=secret#private", "POST", "POST /v1/x%2Fy", "https://example.com:443"},
		{"custom method", "http://[::1]:8080/custom", "M-SEARCH", "M-SEARCH /custom", "http://[::1]:8080"},
		{"root", "https://example.com", "GET", "GET /", "https://example.com"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tracker := &UpstreamTargetTracker{}
			req, err := http.NewRequest(tc.method, tc.rawURL, nil)
			if err != nil {
				t.Fatal(err)
			}
			tracker.ObserveHTTP(req)
			if got, want := tracker.Snapshot(), (UpstreamTarget{Endpoint: tc.endpoint, Origin: tc.origin, Transport: "http"}); got != want {
				t.Fatalf("target = %+v, want %+v", got, want)
			}
		})
	}
}

func TestUpstreamTargetTrackerOmitsUnsafeOrUnavailableTargets(t *testing.T) {
	tracker := &UpstreamTargetTracker{}
	for _, rawURL := range []string{
		"/relative", "ftp://example.com/v1/messages",
		"https://example.com/api_key/private/v1/responses",
		"https://example.com/sk-fake-secret/v1/responses",
		"https://example.com/a%3Fkey%3Dsecret",
		"https://example.com/" + strings.Repeat("x", 2049),
	} {
		tracker.ObserveWebsocket("wss://example.com/responses")
		req, err := http.NewRequest(http.MethodPost, rawURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		tracker.ObserveHTTP(req)
		if got := tracker.Snapshot(); got != (UpstreamTarget{}) {
			t.Fatalf("unsafe target was emitted: %+v", got)
		}
	}
	var nilTracker *UpstreamTargetTracker
	nilTracker.ObserveHTTP(nil)
	nilTracker.ObserveWebsocket("wss://example.com")
	if nilTracker.Snapshot() != (UpstreamTarget{}) {
		t.Fatal("nil tracker produced a target")
	}
}

func TestUpstreamTargetTrackerWebsocketAndIsolation(t *testing.T) {
	first := &UpstreamTargetTracker{}
	second := &UpstreamTargetTracker{}
	ctx := WithUpstreamTargetTracker(t.Context(), first)
	otherCtx := WithUpstreamTargetTracker(ctx, second)
	UpstreamTargetTrackerFromContext(ctx).ObserveWebsocket("wss://user:secret@chatgpt.com/backend-api/codex/responses?token=secret#private")
	want := UpstreamTarget{Endpoint: "/backend-api/codex/responses", Origin: "wss://chatgpt.com", Transport: "websocket"}
	snapshot := first.Snapshot()
	if snapshot != want || second.Snapshot() != (UpstreamTarget{}) {
		t.Fatalf("snapshot = %+v, other = %+v", snapshot, second.Snapshot())
	}
	UpstreamTargetTrackerFromContext(otherCtx).ObserveWebsocketRelay("POST", "https://example.com/v1beta/models/m:streamGenerateContent?key=secret")
	if got := second.Snapshot(); got != (UpstreamTarget{Endpoint: "POST /v1beta/models/m:streamGenerateContent", Origin: "https://example.com", Transport: "websocket_relay"}) {
		t.Fatalf("relay snapshot = %+v", got)
	}
	req, err := http.NewRequest(http.MethodPost, "https://api.openai.com/v1/responses", nil)
	if err != nil {
		t.Fatal(err)
	}
	first.ObserveHTTP(req)
	if got := first.Snapshot(); got.Transport != "http" || got.Endpoint != "POST /v1/responses" {
		t.Fatalf("fallback target = %+v", got)
	}
	if snapshot != want {
		t.Fatalf("published snapshot changed: %+v", snapshot)
	}
}

func TestTrackUpstreamHTTPClientRedirect(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/first" {
			http.Redirect(w, r, "/final?key=secret", http.StatusSeeOther)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	tracker := &UpstreamTargetTracker{}
	client := server.Client()
	wrapped := TrackUpstreamHTTPClient(WithUpstreamTargetTracker(t.Context(), tracker), client)
	req, err := http.NewRequest(http.MethodPost, server.URL+"/first", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := wrapped.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got, want := tracker.Snapshot(), (UpstreamTarget{Endpoint: "GET /final", Origin: server.URL, Transport: "http"}); got != want {
		t.Fatalf("redirect target = %+v, want %+v", got, want)
	}
	if wrapped == client || TrackUpstreamHTTPClient(t.Context(), client) != client {
		t.Fatal("unexpected client mutation or wrapping without a tracker")
	}
}
