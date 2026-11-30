package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	log "github.com/sirupsen/logrus"
)

func TestAuthFileBasenamePrecedenceAndSanitization(t *testing.T) {
	t.Run("prefers FileName over Attributes path", func(t *testing.T) {
		a := &Auth{
			ID:       "id-only-secret.json",
			FileName: "/var/lib/cliproxy/auths/from-filename.json",
			Attributes: map[string]string{
				AttributePath: "/var/lib/cliproxy/auths/from-attr-path.json",
			},
		}
		if got := AuthFileBasename(a); got != "from-filename.json" {
			t.Fatalf("AuthFileBasename() = %q, want from-filename.json", got)
		}
	})

	t.Run("falls back to Attributes path when FileName is empty", func(t *testing.T) {
		a := &Auth{
			ID: "id-only-secret.json",
			Attributes: map[string]string{
				AttributePath: "/var/lib/cliproxy/auths/from-attr-path.json",
			},
		}
		if got := AuthFileBasename(a); got != "from-attr-path.json" {
			t.Fatalf("AuthFileBasename() = %q, want from-attr-path.json", got)
		}
	})

	t.Run("does not fall back to arbitrary auth ID", func(t *testing.T) {
		a := &Auth{
			ID: "sk-live-secret-token-value",
		}
		if got := AuthFileBasename(a); got != "" {
			t.Fatalf("AuthFileBasename() = %q, want empty string", got)
		}
		if got := authFileLabelForLog(a); got != "unknown" {
			t.Fatalf("authFileLabelForLog() = %q, want unknown", got)
		}
	})

	t.Run("handles literal Windows paths on all platforms", func(t *testing.T) {
		cases := []struct {
			name string
			raw  string
			want string
		}{
			{name: "relative backslash", raw: `auth-dir\codex-account.json`, want: "codex-account.json"},
			{name: "drive backslash", raw: `C:\Users\ops\auth-dir\claude-account.json`, want: "claude-account.json"},
			{name: "trailing backslash", raw: `C:\auth-dir\nested\acct.json\`, want: "acct.json"},
			{name: "drive root only", raw: `C:\`, want: ""},
			{name: "dot segment", raw: `C:\auth-dir\.`, want: ""},
			{name: "dotdot segment", raw: `auth-dir\..`, want: ""},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := AuthFileBasename(&Auth{FileName: tc.raw})
				if got != tc.want {
					t.Fatalf("AuthFileBasename(%q) = %q, want %q", tc.raw, got, tc.want)
				}
			})
		}
	})

	t.Run("rejects control characters and falls through to next candidate", func(t *testing.T) {
		a := &Auth{
			FileName: "bad\nforged.json",
			Attributes: map[string]string{
				AttributePath: `C:\auths\safe-fallback.json`,
			},
		}
		if got := AuthFileBasename(a); got != "safe-fallback.json" {
			t.Fatalf("AuthFileBasename() = %q, want safe-fallback.json", got)
		}

		allBad := &Auth{
			ID:       "sk-secret-id",
			FileName: "trailing-newline.json\n",
			Attributes: map[string]string{
				AttributePath: "dir/tab\tname.json",
			},
		}
		if got := AuthFileBasename(allBad); got != "" {
			t.Fatalf("AuthFileBasename(allBad) = %q, want empty string", got)
		}
	})

	t.Run("bounds basename length to 255 bytes", func(t *testing.T) {
		longName := strings.Repeat("a", 300) + ".json"
		got := AuthFileBasename(&Auth{FileName: "/tmp/" + longName})
		if len(got) != maxAuthFileBasenameLen {
			t.Fatalf("len(AuthFileBasename) = %d, want %d", len(got), maxAuthFileBasenameLen)
		}
	})
}

func TestRefreshFailureLogsStructuredFieldsAndRedactsDescriptions(t *testing.T) {
	hook := setupTestLoggerHook(t)
	formatter := &internallogging.LogFormatter{}

	t.Run("expired active credential warns once with basename and allowlisted diagnostic", func(t *testing.T) {
		hook.Reset()
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Second)
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		executor := &mockOAuthErrorExecutor{
			id: "codex",
			errToReturn: errors.New(
				`token refresh failed with status 401: {"error":{"code":"refresh_token_reused","error_description":"do-not-leak-secret-payload"}}`,
			),
		}
		manager.RegisterExecutor(executor)

		auth := &Auth{
			ID:       "codex-active-expired-id",
			FileName: `C:\auth-dir\codex account 1.json`,
			Provider: "codex",
			Status:   StatusActive,
			Metadata: map[string]any{
				"type":          "codex",
				"access_token":  "expired-token",
				"refresh_token": "rt-expired-1",
				"expired":       now.Add(-time.Hour).Format(time.RFC3339),
			},
		}
		if _, errRegister := manager.Register(ctx, auth); errRegister != nil {
			t.Fatalf("Register error: %v", errRegister)
		}

		_, _ = manager.refreshAuthForRequest(ctx, auth.ID, "")
		// Repeat via force refresh with the same rejected token must not spam duplicate warnings.
		_, _ = manager.ForceRefreshAuth(ctx, auth.ID)

		var warns []*log.Entry
		for _, entry := range hook.AllEntries() {
			if entry.Level == log.WarnLevel && entry.Message == "credential refresh failed" {
				warns = append(warns, entry)
			}
		}
		if len(warns) != 1 {
			t.Fatalf("expected 1 deduplicated warn entry, got %d: %#v", len(warns), hook.AllEntries())
		}
		formattedBytes, errFormat := formatter.Format(warns[0])
		if errFormat != nil {
			t.Fatalf("LogFormatter.Format error: %v", errFormat)
		}
		line := string(formattedBytes)
		for _, want := range []string{
			"credential refresh failed",
			"provider=codex",
			`auth_file="codex account 1.json"`,
			`diagnostic="oauth_error=refresh_token_reused status=401"`,
		} {
			if !strings.Contains(line, want) {
				t.Fatalf("formatted warn line %q missing %s", line, want)
			}
		}
		for _, forbidden := range []string{"do-not-leak-secret-payload", `C:\auth-dir`, "codex-active-expired-id"} {
			if strings.Contains(line, forbidden) {
				t.Fatalf("formatted warn line %q leaked %q", line, forbidden)
			}
		}
	})

	t.Run("disabled terminal rejection warns once and never exposes token-like auth ID", func(t *testing.T) {
		hook.Reset()
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Second)
		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		executor := &mockOAuthErrorExecutor{
			id: "claude",
			errToReturn: oauthStatusError{
				code: http.StatusBadRequest,
				msg:  `{"error":"invalid_grant","error_description":"super-secret-description"}`,
			},
		}
		manager.RegisterExecutor(executor)

		auth := &Auth{
			ID:       "sk-plugin-secret-token-id",
			Provider: "claude",
			Disabled: true,
			Status:   StatusDisabled,
			Metadata: map[string]any{
				"access_token":  "expired-token",
				"refresh_token": "rt-disabled-1",
				"expired":       now.Add(-time.Hour).Format(time.RFC3339),
			},
		}
		if _, errRegister := manager.Register(ctx, auth); errRegister != nil {
			t.Fatalf("Register error: %v", errRegister)
		}

		_, _ = manager.refreshAuthForRequest(ctx, auth.ID, "")
		var warns []*log.Entry
		for _, entry := range hook.AllEntries() {
			if entry.Level == log.WarnLevel && entry.Message == "credential refresh failed" {
				warns = append(warns, entry)
			}
		}
		if len(warns) != 1 {
			t.Fatalf("expected 1 warn entry, got %d", len(warns))
		}
		formattedBytes, errFormat := formatter.Format(warns[0])
		if errFormat != nil {
			t.Fatalf("LogFormatter.Format error: %v", errFormat)
		}
		line := string(formattedBytes)
		for _, want := range []string{
			"provider=claude",
			`auth_file="unknown"`,
			`auth_index="`,
			`diagnostic="oauth_error=invalid_grant status=400"`,
		} {
			if !strings.Contains(line, want) {
				t.Fatalf("formatted warn line %q missing %s", line, want)
			}
		}
		for _, forbidden := range []string{"sk-plugin-secret-token-id", "super-secret-description"} {
			if strings.Contains(line, forbidden) {
				t.Fatalf("formatted warn line %q leaked %q", line, forbidden)
			}
		}
	})

	t.Run("unexpired active credential retains structured warning with sanitized provider", func(t *testing.T) {
		hook.Reset()
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Second)
		exp := now.Add(2 * time.Hour)
		payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d}`, exp.Unix())))
		accessToken := "eyJhbGciOiJub25lIn0." + payload + ".sig"

		manager := NewManager(nil, &RoundRobinSelector{}, nil)
		executor := &mockOAuthErrorExecutor{
			id:          "antigravity",
			errToReturn: errors.New(`token refresh failed with status 401: {"error":{"code":"refresh_token_expired","message":"secret-body-text"}}`),
		}
		manager.RegisterExecutor(executor)

		auth := &Auth{
			ID:       "ag-unexpired",
			FileName: "/opt/auths/ag-main.json",
			Provider: "antigravity\n",
			Status:   StatusActive,
			Metadata: map[string]any{
				"access_token":  accessToken,
				"refresh_token": "rt-ag-1",
			},
		}
		if _, errRegister := manager.Register(ctx, auth); errRegister != nil {
			t.Fatalf("Register error: %v", errRegister)
		}

		_, _ = manager.refreshAuthForRequest(ctx, auth.ID, "")
		var matched *log.Entry
		for _, entry := range hook.AllEntries() {
			if entry.Level == log.WarnLevel && strings.Contains(entry.Message, "retaining active credential as access token is unexpired") {
				matched = entry
				break
			}
		}
		if matched == nil {
			t.Fatalf("expected unexpired active refresh warning, got %#v", hook.AllEntries())
		}
		formattedBytes, errFormat := formatter.Format(matched)
		if errFormat != nil {
			t.Fatalf("LogFormatter.Format error: %v", errFormat)
		}
		line := string(formattedBytes)
		if strings.Count(line, "\n") != 1 {
			t.Fatalf("formatted warn line contains unescaped newline: %q", line)
		}
		for _, want := range []string{
			"provider=antigravity",
			`auth_file="ag-main.json"`,
			`diagnostic="oauth_error=refresh_token_expired status=401"`,
		} {
			if !strings.Contains(line, want) {
				t.Fatalf("formatted warn line %q missing %s", line, want)
			}
		}
		if strings.Contains(line, "secret-body-text") {
			t.Fatalf("formatted warn line %q leaked upstream body text", line)
		}
	})
}
