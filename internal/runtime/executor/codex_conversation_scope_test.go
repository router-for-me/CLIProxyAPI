package executor

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func codexScopeTestClientHeaders(conversationID string) http.Header {
	headers := http.Header{}
	headers["session_id"] = []string{conversationID}
	headers.Set("X-Codex-Turn-State", "turn-state-from-previous-account")
	headers.Set("X-Codex-Window-Id", conversationID+":0")
	return headers
}

func codexScopeTestOAuth(id string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{ID: id, Provider: "codex", Metadata: map[string]any{"account_id": "acct-" + id}}
}

func TestCodexWebsocketHeadersScopeConversationToAccount(t *testing.T) {
	conversationID := uuid.NewString()
	cfg := &config.Config{}
	first := applyCodexWebsocketHeaders(context.Background(), http.Header{}, codexScopeTestOAuth(t.Name()+"-a"), "token-a", cfg, true, codexScopeTestClientHeaders(conversationID))
	if got := codexSessionHeaderValue(first); got != conversationID {
		t.Fatalf("first account session_id = %q, want %q", got, conversationID)
	}
	if got := first.Get("X-Codex-Turn-State"); got == "" {
		t.Fatal("first account lost the client's turn-state")
	}

	second := applyCodexWebsocketHeaders(context.Background(), http.Header{}, codexScopeTestOAuth(t.Name()+"-b"), "token-b", cfg, true, codexScopeTestClientHeaders(conversationID))
	if got := codexSessionHeaderValue(second); got == "" || got == conversationID {
		t.Fatalf("second account session_id = %q, want a per-account id", got)
	}
	if got := second.Get("X-Codex-Turn-State"); got != "" {
		t.Fatalf("turn-state forwarded to a different account: %q", got)
	}
}

func TestCodexHTTPHeadersScopeConversationToAccount(t *testing.T) {
	conversationID := uuid.NewString()
	cfg := &config.Config{}
	build := func(auth *cliproxyauth.Auth) http.Header {
		req, err := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", nil)
		if err != nil {
			t.Fatal(err)
		}
		// cacheHelperDoc sets Session-Id from the prompt cache key before headers are applied.
		req.Header.Set("Session-Id", conversationID)
		applyCodexHeaders(req, auth, "token", true, cfg, codexScopeTestClientHeaders(conversationID))
		return req.Header
	}
	first := build(codexScopeTestOAuth(t.Name() + "-a"))
	if got := first.Get("X-Codex-Turn-State"); got == "" {
		t.Fatal("first account lost the client's turn-state")
	}
	second := build(codexScopeTestOAuth(t.Name() + "-b"))
	if got := second.Get("X-Codex-Turn-State"); got != "" {
		t.Fatalf("turn-state forwarded to a different account: %q", got)
	}
	if got := second.Get("Session-Id"); got == "" || got == conversationID {
		t.Fatalf("second account Session-Id = %q, want a per-account id", got)
	}
	if got := second.Get("X-Codex-Window-Id"); got != second.Get("Session-Id")+":0" {
		t.Fatalf("window id not rescoped: %q", got)
	}
}

func TestCodexConversationScopeSkipsAPIKeys(t *testing.T) {
	key := &cliproxyauth.Auth{ID: "key", Provider: "codex", Attributes: map[string]string{"api_key": "sk-test"}}
	if got := codexConversationScopeAuthID(key); got != "" {
		t.Fatalf("API-key credential scoped as %q", got)
	}
}
