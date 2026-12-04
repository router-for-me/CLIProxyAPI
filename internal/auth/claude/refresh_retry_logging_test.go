package claude

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

type claudeLogRoundTripFunc func(*http.Request) (*http.Response, error)

func (f claudeLogRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestRefreshTokensWithRetryLogsSanitizedDebugNotWarn(t *testing.T) {
	resetClaudeRefreshState()
	t.Cleanup(resetClaudeRefreshState)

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

	auth := &ClaudeAuth{
		httpClient: &http.Client{
			Transport: claudeLogRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusBadRequest,
					Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_grant","error_description":"claude-secret-body-leak"}`)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			}),
		},
	}

	if _, errRefresh := auth.RefreshTokensWithRetry(context.Background(), "claude-rt-log-test", 2); errRefresh == nil {
		t.Fatal("expected RefreshTokensWithRetry error")
	}

	var debugMatched bool
	for _, entry := range hook.AllEntries() {
		if entry.Level == log.WarnLevel && strings.Contains(strings.ToLower(entry.Message), "token refresh attempt") {
			t.Fatalf("unexpected warn log from Claude provider retry loop: %q", entry.Message)
		}
		if entry.Level == log.DebugLevel && strings.Contains(entry.Message, "token refresh attempt 1 failed") {
			debugMatched = true
			if entry.Data["provider"] != "claude" {
				t.Fatalf("debug entry provider = %v, want claude", entry.Data["provider"])
			}
			if !strings.Contains(entry.Message, "oauth_error=invalid_grant") || !strings.Contains(entry.Message, "status=400") {
				t.Fatalf("debug entry missing allowlisted signals: %q", entry.Message)
			}
			if strings.Contains(entry.Message, "claude-secret-body-leak") {
				t.Fatalf("debug entry leaked upstream error_description: %q", entry.Message)
			}
		}
	}
	if !debugMatched {
		t.Fatalf("expected sanitized Claude debug entry, got: %#v", hook.AllEntries())
	}
}
