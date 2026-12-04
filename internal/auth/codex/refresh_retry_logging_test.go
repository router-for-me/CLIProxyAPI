package codex

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

func setupCodexLogHook(t *testing.T) *logtest.Hook {
	t.Helper()
	_, hook := logtest.NewNullLogger()
	oldLevel := log.GetLevel()
	log.SetLevel(log.DebugLevel)

	savedHooks := make(log.LevelHooks)
	for lvl, hs := range log.StandardLogger().Hooks {
		savedHooks[lvl] = append([]log.Hook(nil), hs...)
	}

	log.AddHook(hook)
	t.Cleanup(func() {
		log.SetLevel(oldLevel)
		log.StandardLogger().ReplaceHooks(savedHooks)
	})
	return hook
}

func TestRefreshTokensWithRetryLogsSanitizedDebugNotWarn(t *testing.T) {
	resetCodexRefreshGroupForTest()
	t.Cleanup(resetCodexRefreshGroupForTest)
	hook := setupCodexLogHook(t)

	auth := &CodexAuth{
		refreshJournal: &memoryRefreshJournal{},
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"refresh_token_reused","error_description":"codex-secret-body-leak"}}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			}),
		},
	}

	if _, errRefresh := auth.RefreshTokensWithRetry(context.Background(), "rt-log-test", 2); errRefresh == nil {
		t.Fatal("expected RefreshTokensWithRetry error")
	}

	var debugMatched bool
	for _, entry := range hook.AllEntries() {
		if entry.Level == log.WarnLevel && strings.Contains(strings.ToLower(entry.Message), "token refresh attempt") {
			t.Fatalf("unexpected warn log from provider retry loop: %q", entry.Message)
		}
		if entry.Level == log.DebugLevel && strings.Contains(entry.Message, "token refresh attempt 1 failed") {
			debugMatched = true
			if entry.Data["provider"] != "codex" {
				t.Fatalf("debug entry provider = %v, want codex", entry.Data["provider"])
			}
			if !strings.Contains(entry.Message, "oauth_error=refresh_token_reused") || !strings.Contains(entry.Message, "status=401") {
				t.Fatalf("debug entry missing allowlisted signals: %q", entry.Message)
			}
			if strings.Contains(entry.Message, "codex-secret-body-leak") {
				t.Fatalf("debug entry leaked upstream error_description: %q", entry.Message)
			}
		}
	}
	if !debugMatched {
		t.Fatalf("expected sanitized debug entry, got: %#v", hook.AllEntries())
	}
}

func TestRefreshSIWCTokensWithRetryLogsSanitizedDebugNotWarn(t *testing.T) {
	resetCodexRefreshGroupForTest()
	t.Cleanup(resetCodexRefreshGroupForTest)
	hook := setupCodexLogHook(t)

	auth := &CodexAuth{
		refreshJournal: &memoryRefreshJournal{},
		httpClient: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_grant","error_description":"siwc-secret-body-leak"}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			}),
		},
	}

	if _, errRefresh := auth.RefreshSIWCTokensWithRetry(context.Background(), "siwc-rt-log-test", "oaiapp_test", "", 2); errRefresh == nil {
		t.Fatal("expected RefreshSIWCTokensWithRetry error")
	}

	var debugMatched bool
	for _, entry := range hook.AllEntries() {
		if entry.Level == log.WarnLevel && strings.Contains(strings.ToLower(entry.Message), "token refresh attempt") {
			t.Fatalf("unexpected warn log from SIWC provider retry loop: %q", entry.Message)
		}
		if entry.Level == log.DebugLevel && strings.Contains(entry.Message, "SIWC token refresh attempt 1 failed") {
			debugMatched = true
			if entry.Data["provider"] != "codex" {
				t.Fatalf("debug entry provider = %v, want codex", entry.Data["provider"])
			}
			if !strings.Contains(entry.Message, "oauth_error=invalid_grant") {
				t.Fatalf("debug entry missing allowlisted signal: %q", entry.Message)
			}
			if strings.Contains(entry.Message, "siwc-secret-body-leak") {
				t.Fatalf("debug entry leaked upstream error_description: %q", entry.Message)
			}
		}
	}
	if !debugMatched {
		t.Fatalf("expected sanitized SIWC debug entry, got: %#v", hook.AllEntries())
	}
}
