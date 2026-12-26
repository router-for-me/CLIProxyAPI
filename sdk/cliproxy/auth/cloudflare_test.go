package auth

import (
	"context"
	"net/http"
	"testing"
)

func TestIsCloudflareEdgeChallenge(t *testing.T) {
	challengeHeaders := http.Header{"Cf-Mitigated": []string{"challenge"}}
	cases := []struct {
		name       string
		statusCode int
		headers    http.Header
		body       []byte
		want       bool
	}{
		{
			name:       "403 cf-mitigated header",
			statusCode: http.StatusForbidden,
			headers:    challengeHeaders,
			want:       true,
		},
		{
			name:       "503 cf-mitigated header",
			statusCode: http.StatusServiceUnavailable,
			headers:    http.Header{"CF-Mitigated": []string{" Challenge "}},
			want:       true,
		},
		{
			name:       "403 just a moment html",
			statusCode: http.StatusForbidden,
			body:       []byte(`<html><head><title>Just a moment...</title></head><body>Checking browser</body></html>`),
			want:       true,
		},
		{
			name:       "503 just a moment with cloudflare marker",
			statusCode: http.StatusServiceUnavailable,
			body:       []byte(`<html><title>Just a moment</title><body>Cloudflare ray id</body></html>`),
			want:       true,
		},
		{
			name:       "403 browser_signature_banned",
			statusCode: http.StatusForbidden,
			body:       []byte(`{"error":"browser_signature_banned"}`),
			want:       true,
		},
		{
			name:       "403 error 1010",
			statusCode: http.StatusForbidden,
			body:       []byte(`Error 1010: Access denied`),
			want:       true,
		},
		{
			name:       "403 error code 1010",
			statusCode: http.StatusForbidden,
			body:       []byte("  error code: 1010\n"),
			want:       true,
		},
		{
			name:       "403 error 10100 prefix collision ignored",
			statusCode: http.StatusForbidden,
			body:       []byte(`error 10100 unrelated`),
			want:       false,
		},
		{
			name:       "403 error code 10100 prefix collision ignored",
			statusCode: http.StatusForbidden,
			body:       []byte(`error code: 10100`),
			want:       false,
		},
		{
			name:       "403 unrelated forbidden json",
			statusCode: http.StatusForbidden,
			body:       []byte(`{"error":"permission_denied"}`),
			want:       false,
		},
		{
			name:       "200 ignored even with header",
			statusCode: http.StatusOK,
			headers:    challengeHeaders,
			body:       []byte(`Just a moment...`),
			want:       false,
		},
		{
			name:       "401 ignored even with body",
			statusCode: http.StatusUnauthorized,
			body:       []byte(`Just a moment...`),
			want:       false,
		},
		{
			name:       "502 origin error ignored",
			statusCode: http.StatusBadGateway,
			headers:    challengeHeaders,
			body:       []byte(`cf-mitigated: challenge`),
			want:       false,
		},
		{
			name:       "520 origin error ignored",
			statusCode: 520,
			body:       []byte(`cf-error-520 Web server is returning an unknown error`),
			want:       false,
		},
		{
			name:       "403 nil headers and empty body",
			statusCode: http.StatusForbidden,
			want:       false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsCloudflareEdgeChallenge(tc.statusCode, tc.headers, tc.body); got != tc.want {
				t.Fatalf("IsCloudflareEdgeChallenge(%d, %v, %q) = %v, want %v", tc.statusCode, tc.headers, string(tc.body), got, tc.want)
			}
		})
	}
}

func TestManager_MarkResult_CloudflareEdgeChallengeTransientNeverDisables(t *testing.T) {
	cases := []struct {
		name       string
		statusCode int
		message    string
	}{
		{
			name:       "403 challenge",
			statusCode: http.StatusForbidden,
			message:    "cf-mitigated: challenge",
		},
		{
			name:       "503 challenge",
			statusCode: http.StatusServiceUnavailable,
			message:    "<html><title>Just a moment...</title><body>cf-mitigated: challenge</body></html>",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(nil, nil, nil)
			auth := &Auth{
				ID:       "auth-cf-edge-" + tc.name,
				Provider: "gemini",
				Status:   StatusActive,
			}
			m.Register(context.Background(), auth)

			m.MarkResult(context.Background(), Result{
				AuthID:   auth.ID,
				Provider: "gemini",
				Model:    "gemini-2.5-flash",
				Success:  false,
				Error: &Error{
					HTTPStatus: tc.statusCode,
					Message:    tc.message,
				},
			})

			updated, ok := m.GetByID(auth.ID)
			if !ok || updated == nil {
				t.Fatalf("expected auth %s to exist", auth.ID)
			}
			if updated.Disabled || updated.Status == StatusDisabled {
				t.Fatalf("expected auth not to be permanently disabled for %s, got disabled=%v status=%s", tc.name, updated.Disabled, updated.Status)
			}
			state := updated.ModelStates["gemini-2.5-flash"]
			if state == nil {
				t.Fatalf("expected model state to be recorded for %s", tc.name)
			}
			if state.Status == StatusDisabled {
				t.Fatalf("expected model state not to be disabled for %s", tc.name)
			}
			if state.NextRetryAfter.IsZero() {
				t.Fatalf("expected transient backoff NextRetryAfter to be set for %s", tc.name)
			}
		})
	}
}
