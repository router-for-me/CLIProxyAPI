package home

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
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
			return respBulk(`{"access_token":"downscoped-home-tok","expires_in":3599,"verified_grant_scope":"grant-scope-abc"}`)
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
			return respBulk(`{"access_token":"clamped-tok","expires_in":999999999999,"verified_access_token_sha256":"sha256-clamp"}`)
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
		if tokClamped != "clamped-tok" || expClamped != maxHomeAICodeTokenExpiresInSeconds {
			t.Fatalf("clamped = (%q, %d), want (%q, %d)", tokClamped, expClamped, "clamped-tok", maxHomeAICodeTokenExpiresInSeconds)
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
			{name: "json_scope_insufficient", reply: respBulk(`{"error":{"type":"scope_insufficient","message":"missing auth/aicode"}}`)},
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

	t.Run("preserves transient errors and rejects invalid payloads without mapping to scope insufficient", func(t *testing.T) {
		cases := []struct {
			name       string
			reply      string
			wantSubstr string
		}{
			{name: "transient_refresh_unavailable", reply: respBulk(`{"error":{"type":"refresh_temporarily_unavailable","message":"upstream 503"}}`), wantSubstr: "refresh_temporarily_unavailable"},
			{name: "empty_access_token", reply: respBulk(`{"access_token":"","expires_in":3600}`), wantSubstr: "empty"},
			{name: "zero_expires_in", reply: respBulk(`{"access_token":"tok","expires_in":0}`), wantSubstr: "expires_in"},
			{name: "negative_expires_in", reply: respBulk(`{"access_token":"tok","expires_in":-10}`), wantSubstr: "expires_in"},
			{name: "missing_expires_in", reply: respBulk(`{"access_token":"tok"}`), wantSubstr: "expires_in"},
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
}
