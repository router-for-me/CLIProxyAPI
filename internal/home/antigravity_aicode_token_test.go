package home

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
)

func TestGetAntigravityAICodeToken(t *testing.T) {
	const resp3HelloReply = "%6\r\n$6\r\nserver\r\n$5\r\nredis\r\n$5\r\nproto\r\n:3\r\n$2\r\nid\r\n:1\r\n$4\r\nmode\r\n$10\r\nstandalone\r\n$4\r\nrole\r\n$6\r\nmaster\r\n$7\r\nmodules\r\n*0\r\n"
	respBulk := func(body string) string {
		return fmt.Sprintf("$%d\r\n%s\r\n", len(body), body)
	}
	handleGET := func(fn func(key string) string) func(args []string) string {
		return func(args []string) string {
			if len(args) > 0 && strings.EqualFold(args[0], "HELLO") {
				return resp3HelloReply
			}
			if len(args) == 2 && strings.EqualFold(args[0], "GET") {
				return fn(args[1])
			}
			return "+OK\r\n"
		}
	}

	t.Run("success parses verified grant_scope and access_token_sha256 responses and clamps huge values", func(t *testing.T) {
		var seenKey string
		client, _ := newRedisCommandTestClient(t, handleGET(func(key string) string {
			seenKey = key
			return respBulk(`{"access_token":"downscoped-home-tok","expires_in":3599,"scope":"https://www.googleapis.com/auth/aicode","verified_grant_scope":"grant-scope-abc"}`)
		}))

		tok, exp, err := client.GetAntigravityAICodeToken(context.Background(), "auth-idx-1", "grant-scope-abc", "sha256-deadbeef")
		if err != nil {
			t.Fatalf("GetAntigravityAICodeToken() error = %v", err)
		}
		if tok != "downscoped-home-tok" || exp != 3599 {
			t.Fatalf("GetAntigravityAICodeToken() = (%q, %d), want (%q, 3599)", tok, exp, "downscoped-home-tok")
		}
		if gotType := ojson.Get(seenKey, "type").String(); gotType != "aicode-token" {
			t.Fatalf("request type = %q, want aicode-token (key=%s)", gotType, seenKey)
		}
		if gotIdx := ojson.Get(seenKey, "auth_index").String(); gotIdx != "auth-idx-1" {
			t.Fatalf("request auth_index = %q, want auth-idx-1 (key=%s)", gotIdx, seenKey)
		}
		if gotGrant := ojson.Get(seenKey, "grant_scope").String(); gotGrant != "grant-scope-abc" {
			t.Fatalf("request grant_scope = %q, want grant-scope-abc (key=%s)", gotGrant, seenKey)
		}
		if gotHash := ojson.Get(seenKey, "access_token_sha256").String(); gotHash != "sha256-deadbeef" {
			t.Fatalf("request access_token_sha256 = %q, want sha256-deadbeef (key=%s)", gotHash, seenKey)
		}

		var clampKey string
		clientClamp, _ := newRedisCommandTestClient(t, handleGET(func(key string) string {
			clampKey = key
			return respBulk(`{"access_token":"clamped-tok","expires_in":999999999999,"scope":"https://www.googleapis.com/auth/aicode","verified_access_token_sha256":"sha256-clamp"}`)
		}))
		tokClamped, expClamped, errClamp := clientClamp.GetAntigravityAICodeToken(context.Background(), "auth-idx-clamp", "", "sha256-clamp")
		if ojson.Get(clampKey, "grant_scope").Exists() {
			t.Fatalf("expected empty grant_scope omitted from key: %s", clampKey)
		}
		if gotHash := ojson.Get(clampKey, "access_token_sha256").String(); gotHash != "sha256-clamp" {
			t.Fatalf("request access_token_sha256 = %q, want sha256-clamp (key=%s)", gotHash, clampKey)
		}
		if errClamp != nil {
			t.Fatalf("clamped GetAntigravityAICodeToken() error = %v", errClamp)
		}
		if tokClamped != "clamped-tok" || expClamped != antigravity.AICodeTokenMaxTTLSeconds {
			t.Fatalf("clamped = (%q, %d), want (%q, %d)", tokClamped, expClamped, "clamped-tok", antigravity.AICodeTokenMaxTTLSeconds)
		}
	})

	t.Run("rejects empty grant_scope and empty access_token_sha256 locally without calling Home", func(t *testing.T) {
		var getCalls atomic.Int32
		client, _ := newRedisCommandTestClient(t, handleGET(func(string) string {
			getCalls.Add(1)
			return respBulk(`{"access_token":"should-never-be-called","expires_in":3600}`)
		}))
		for _, tc := range []struct {
			name  string
			grant string
			hash  string
		}{
			{name: "both_empty", grant: "", hash: ""},
			{name: "both_whitespace", grant: "  \t ", hash: " \n "},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tok, exp, errEmpty := client.GetAntigravityAICodeToken(context.Background(), "auth-idx-unbound", tc.grant, tc.hash)
				if !errors.Is(errEmpty, ErrAuthNotFound) || tok != "" || exp != 0 {
					t.Fatalf("GetAntigravityAICodeToken() = (%q, %d, %v), want (\"\", 0, ErrAuthNotFound)", tok, exp, errEmpty)
				}
			})
		}
		if getCalls.Load() != 0 {
			t.Fatalf("Home GET was called %d time(s) for unbound request, want 0", getCalls.Load())
		}
	})

	t.Run("rejects unverified or mismatched binding responses with ErrAuthNotFound", func(t *testing.T) {
		cases := []struct {
			name  string
			grant string
			hash  string
			reply string
		}{
			{
				name:  "older_home_omits_verified_grant_scope",
				grant: "grant-scope-a",
				hash:  "sha256-a",
				reply: respBulk(`{"access_token":"unverified-tok","expires_in":3600}`),
			},
			{
				name:  "older_home_omits_verified_access_token_sha256",
				grant: "",
				hash:  "sha256-a",
				reply: respBulk(`{"access_token":"unverified-tok","expires_in":3600}`),
			},
			{
				name:  "grant_requested_but_only_hash_echoed",
				grant: "grant-scope-a",
				hash:  "sha256-a",
				reply: respBulk(`{"access_token":"unverified-tok","expires_in":3600,"verified_access_token_sha256":"sha256-a"}`),
			},
			{
				name:  "mismatched_verified_grant_scope",
				grant: "grant-scope-a",
				hash:  "sha256-a",
				reply: respBulk(`{"access_token":"wrong-cred-tok","expires_in":3600,"verified_grant_scope":"grant-scope-b"}`),
			},
			{
				name:  "non_string_verified_grant_scope",
				grant: "grant-scope-a",
				hash:  "",
				reply: respBulk(`{"access_token":"wrong-type-tok","expires_in":3600,"verified_grant_scope":123}`),
			},
			{
				name:  "mismatched_verified_access_token_sha256",
				grant: "",
				hash:  "sha256-a",
				reply: respBulk(`{"access_token":"wrong-hash-tok","expires_in":3600,"verified_access_token_sha256":"sha256-b"}`),
			},
			{
				name:  "empty_verified_access_token_sha256",
				grant: "",
				hash:  "sha256-a",
				reply: respBulk(`{"access_token":"empty-hash-tok","expires_in":3600,"verified_access_token_sha256":""}`),
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				client, _ := newRedisCommandTestClient(t, handleGET(func(string) string {
					return tc.reply
				}))
				tok, exp, errVerify := client.GetAntigravityAICodeToken(context.Background(), "auth-idx-verify", tc.grant, tc.hash)
				if !errors.Is(errVerify, ErrAuthNotFound) || tok != "" || exp != 0 {
					t.Fatalf("GetAntigravityAICodeToken() = (%q, %d, %v), want (\"\", 0, ErrAuthNotFound)", tok, exp, errVerify)
				}
				if errors.Is(errVerify, ErrAntigravityAICodeScopeInsufficient) {
					t.Fatalf("err = %v, must NOT map to ErrAntigravityAICodeScopeInsufficient", errVerify)
				}
			})
		}
	})

	t.Run("maps scope_insufficient and unsupported_type and legacy unsupported type to ErrAntigravityAICodeScopeInsufficient", func(t *testing.T) {
		cases := []struct {
			name  string
			reply string
		}{
			{name: "json_scope_insufficient", reply: respBulk(`{"error":{"type":"scope_insufficient","message":"credential lacks auth/aicode scope"}}`)},
			{name: "json_unsupported_type", reply: respBulk(`{"error":{"type":"unsupported_type","message":"unknown type"}}`)},
			{name: "json_legacy_unsupported_message", reply: respBulk(`{"error":{"type":"invalid_request","message":"unsupported type"}}`)},
			{name: "resp_legacy_unsupported_error", reply: "-ERR unsupported type\r\n"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				client, _ := newRedisCommandTestClient(t, handleGET(func(string) string {
					return tc.reply
				}))
				_, _, err := client.GetAntigravityAICodeToken(context.Background(), "auth-idx-scope", "grant-scope", "hash-1")
				if !errors.Is(err, ErrAntigravityAICodeScopeInsufficient) {
					t.Fatalf("err = %v, want ErrAntigravityAICodeScopeInsufficient", err)
				}
			})
		}
	})

	t.Run("decodes Home invalid grant fixture", func(t *testing.T) {
		// Matches the exact GET aicode-token error encoded by Home.
		const fixture = `{"error":{"type":"invalid_aicode_token","message":"aicode token exchange returned an invalid access token or lifetime"}}`
		client, _ := newRedisCommandTestClient(t, handleGET(func(string) string { return respBulk(fixture) }))
		tok, exp, err := client.GetAntigravityAICodeToken(t.Context(), "auth-idx", "grant-scope", "")
		if tok != "" || exp != 0 || !errors.Is(err, antigravity.ErrInvalidAICodeToken) {
			t.Fatalf("decoded (%q, %d, %v), want invalid token error", tok, exp, err)
		}
	})

	t.Run("decodes Home policy denial as terminal", func(t *testing.T) {
		const fixture = `{"error":{"type":"aicode_policy_denied","message":"aicode token denied by upstream policy"}}`
		client, _ := newRedisCommandTestClient(t, handleGET(func(string) string { return respBulk(fixture) }))
		tok, exp, err := client.GetAntigravityAICodeToken(t.Context(), "auth-idx", "grant-scope", "")
		var stop interface{ IsRequestStop() bool }
		if tok != "" || exp != 0 || !errors.Is(err, ErrAntigravityAICodePolicyDenied) || !errors.As(err, &stop) || !stop.IsRequestStop() {
			t.Fatalf("decoded (%q, %d, %v), want terminal policy denial", tok, exp, err)
		}
	})

	t.Run("maps auth_not_found and nil bulk to ErrAuthNotFound", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			reply string
		}{
			{name: "json_auth_not_found", reply: respBulk(`{"error":{"type":"auth_not_found","message":"missing"}}`)},
			{name: "json_auth_mismatch", reply: respBulk(`{"error":{"type":"auth_mismatch","message":"credential replaced"}}`)},
			{name: "redis_nil", reply: "$-1\r\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				client, _ := newRedisCommandTestClient(t, handleGET(func(string) string {
					return tc.reply
				}))
				_, _, err := client.GetAntigravityAICodeToken(context.Background(), "auth-idx-missing", "grant-a", "hash-a")
				if !errors.Is(err, ErrAuthNotFound) {
					t.Fatalf("err = %v, want ErrAuthNotFound", err)
				}
			})
		}
	})

	t.Run("preserves transient errors and invalid JSON without mapping to scope insufficient", func(t *testing.T) {
		cases := []struct {
			name       string
			reply      string
			wantSubstr string
		}{
			{name: "transient_refresh_unavailable", reply: respBulk(`{"error":{"type":"refresh_temporarily_unavailable","message":"upstream 503"}}`), wantSubstr: "refresh_temporarily_unavailable"},
			{name: "invalid_json", reply: respBulk(`not-json`), wantSubstr: "invalid"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				client, _ := newRedisCommandTestClient(t, handleGET(func(string) string {
					return tc.reply
				}))
				_, _, err := client.GetAntigravityAICodeToken(context.Background(), "auth-idx-transient", "grant-t", "hash-t")
				if err == nil {
					t.Fatal("expected non-nil error")
				}
				if errors.Is(err, ErrAntigravityAICodeScopeInsufficient) {
					t.Fatalf("err = %v, must NOT map to ErrAntigravityAICodeScopeInsufficient", err)
				}
				if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.wantSubstr)) {
					t.Fatalf("err = %q, want substring %q", err.Error(), tc.wantSubstr)
				}
			})
		}
	})

	t.Run("GetAntigravityAICodeTokenWithForceRefresh forwards rejected token SHA-256 fingerprint and force_refresh without leaking raw token", func(t *testing.T) {
		var seenKey string
		client, _ := newRedisCommandTestClient(t, handleGET(func(key string) string {
			seenKey = key
			return respBulk(`{"access_token":"reminted-home-tok","expires_in":3599,"scope":"https://www.googleapis.com/auth/aicode","verified_grant_scope":"grant-scope-force"}`)
		}))
		const rejectedSHA256 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		tok, exp, err := client.GetAntigravityAICodeTokenWithForceRefresh(context.Background(), "auth-idx-force", "grant-scope-force", "sha256-obs", rejectedSHA256)
		if err != nil {
			t.Fatalf("GetAntigravityAICodeTokenWithForceRefresh() error = %v", err)
		}
		if tok != "reminted-home-tok" || exp != 3599 {
			t.Fatalf("got (%q, %d), want (reminted-home-tok, 3599)", tok, exp)
		}
		if !ojson.Get(seenKey, "force_refresh").Bool() {
			t.Fatalf("force_refresh = false, want true (key=%s)", seenKey)
		}
		if got := ojson.Get(seenKey, "rejected_aicode_token_sha256").String(); got != rejectedSHA256 {
			t.Fatalf("rejected_aicode_token_sha256 = %q, want %q (key=%s)", got, rejectedSHA256, seenKey)
		}

		// Normal GetAntigravityAICodeToken must omit force_refresh and rejected_aicode_token_sha256.
		var normalKey string
		clientNormal, _ := newRedisCommandTestClient(t, handleGET(func(key string) string {
			normalKey = key
			return respBulk(`{"access_token":"normal-home-tok","expires_in":3599,"scope":"https://www.googleapis.com/auth/aicode","verified_grant_scope":"grant-scope-normal"}`)
		}))
		if _, _, errNormal := clientNormal.GetAntigravityAICodeToken(context.Background(), "auth-idx-normal", "grant-scope-normal", "sha256-obs"); errNormal != nil {
			t.Fatalf("GetAntigravityAICodeToken() error = %v", errNormal)
		}
		if ojson.Get(normalKey, "force_refresh").Exists() || ojson.Get(normalKey, "rejected_aicode_token_sha256").Exists() {
			t.Fatalf("normal aicode-token request unexpectedly included force refresh fields: %s", normalKey)
		}
	})

	t.Run("distinguishes missing scope from malformed grant fields", func(t *testing.T) {
		validCases := []struct {
			name  string
			reply string
		}{
			{name: "exact_single_aicode_scope", reply: respBulk(`{"access_token":"scoped-ok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode","verified_grant_scope":"grant-ok"}`)},
			{name: "exact_single_aicode_scope_padded", reply: respBulk(`{"access_token":"scoped-pad","expires_in":3600,"scope":"  https://www.googleapis.com/auth/aicode  ","verified_grant_scope":"grant-ok"}`)},
		}
		for _, tc := range validCases {
			t.Run("valid/"+tc.name, func(t *testing.T) {
				client, _ := newRedisCommandTestClient(t, handleGET(func(string) string { return tc.reply }))
				tok, exp, errValid := client.GetAntigravityAICodeToken(context.Background(), "auth-idx-s", "grant-ok", "hash-ok")
				if errValid != nil || tok == "" || exp != 3600 {
					t.Fatalf("GetAntigravityAICodeToken(%s) = (%q, %d, %v), want valid token", tc.name, tok, exp, errValid)
				}
			})
		}

		invalidCases := []struct {
			name    string
			reply   string
			wantErr error
		}{
			{name: "missing_scope", reply: respBulk(`{"access_token":"no-scope-tok","expires_in":3600,"verified_grant_scope":"grant-bad"}`), wantErr: ErrAntigravityAICodeScopeInsufficient},
			{name: "null_scope", reply: respBulk(`{"access_token":"null-scope-tok","expires_in":3600,"scope":null,"verified_grant_scope":"grant-bad"}`), wantErr: ErrAntigravityAICodeScopeInsufficient},
			{name: "empty_scope", reply: respBulk(`{"access_token":"empty-scope-tok","expires_in":3600,"scope":"","verified_grant_scope":"grant-bad"}`), wantErr: ErrAntigravityAICodeScopeInsufficient},
			{name: "whitespace_scope", reply: respBulk(`{"access_token":"ws-scope-tok","expires_in":3600,"scope":"   \t ","verified_grant_scope":"grant-bad"}`), wantErr: ErrAntigravityAICodeScopeInsufficient},
			{name: "multi_scope", reply: respBulk(`{"access_token":"broad-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode https://www.googleapis.com/auth/cloud-platform","verified_grant_scope":"grant-bad"}`), wantErr: ErrAntigravityAICodeScopeInsufficient},
			{name: "wrong_scope", reply: respBulk(`{"access_token":"wrong-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/cloud-platform","verified_grant_scope":"grant-bad"}`), wantErr: ErrAntigravityAICodeScopeInsufficient},
			{name: "non_string_scope_number", reply: respBulk(`{"access_token":"bad-type","expires_in":3600,"scope":123,"verified_grant_scope":"grant-bad"}`), wantErr: nil},
			{name: "non_string_scope_array", reply: respBulk(`{"access_token":"bad-arr","expires_in":3600,"scope":["https://www.googleapis.com/auth/aicode"],"verified_grant_scope":"grant-bad"}`), wantErr: nil},
			{name: "empty_access_token", reply: respBulk(`{"access_token":"","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode","verified_grant_scope":"grant-bad"}`), wantErr: antigravity.ErrInvalidAICodeToken},
			{name: "missing_access_token", reply: respBulk(`{"expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode","verified_grant_scope":"grant-bad"}`), wantErr: antigravity.ErrInvalidAICodeToken},
			{name: "zero_expires_in", reply: respBulk(`{"access_token":"tok","expires_in":0,"scope":"https://www.googleapis.com/auth/aicode","verified_grant_scope":"grant-bad"}`), wantErr: antigravity.ErrInvalidAICodeToken},
			{name: "negative_expires_in", reply: respBulk(`{"access_token":"tok","expires_in":-10,"scope":"https://www.googleapis.com/auth/aicode","verified_grant_scope":"grant-bad"}`), wantErr: antigravity.ErrInvalidAICodeToken},
			{name: "missing_expires_in", reply: respBulk(`{"access_token":"tok","scope":"https://www.googleapis.com/auth/aicode","verified_grant_scope":"grant-bad"}`), wantErr: antigravity.ErrInvalidAICodeToken},
			{name: "string_expiry", reply: respBulk(`{"access_token":"tok","expires_in":"3600","scope":"https://www.googleapis.com/auth/aicode","verified_grant_scope":"grant-bad"}`), wantErr: antigravity.ErrInvalidAICodeToken},
			{name: "fractional_expiry", reply: respBulk(`{"access_token":"tok","expires_in":3600.5,"scope":"https://www.googleapis.com/auth/aicode","verified_grant_scope":"grant-bad"}`), wantErr: antigravity.ErrInvalidAICodeToken},
			{name: "boolean_expiry", reply: respBulk(`{"access_token":"tok","expires_in":true,"scope":"https://www.googleapis.com/auth/aicode","verified_grant_scope":"grant-bad"}`), wantErr: antigravity.ErrInvalidAICodeToken},
			{name: "non_integer_token_type", reply: respBulk(`{"access_token":"tok","expires_in":36e2,"scope":"https://www.googleapis.com/auth/aicode","verified_grant_scope":"grant-bad"}`), wantErr: antigravity.ErrInvalidAICodeToken},
		}
		for _, tc := range invalidCases {
			t.Run("invalid/"+tc.name, func(t *testing.T) {
				client, _ := newRedisCommandTestClient(t, handleGET(func(string) string { return tc.reply }))
				tok, exp, errInvalid := client.GetAntigravityAICodeToken(context.Background(), "auth-idx-s", "grant-bad", "hash-bad")
				if errInvalid == nil || tok != "" || exp != 0 || (tc.wantErr != nil && !errors.Is(errInvalid, tc.wantErr)) {
					t.Fatalf("GetAntigravityAICodeToken(%s) = (%q, %d, %v), want rejection with %v", tc.name, tok, exp, errInvalid, tc.wantErr)
				}
				if tc.wantErr == nil && errors.Is(errInvalid, ErrAntigravityAICodeScopeInsufficient) {
					t.Fatal("invalid scope type was treated as a scope denial")
				}
			})
		}
	})
}
