package helps

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
)

type fakeScopeClock struct{ now time.Time }

func (c *fakeScopeClock) Now() time.Time { return c.now }

func newTestScopeStore() (*codexConversationScopeStore, *fakeScopeClock) {
	clock := &fakeScopeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	return newCodexConversationScopeStore(clock.Now), clock
}

const testConversationID = "019a0000-1111-7222-8333-944445555666"

func codexTestHeaders() http.Header {
	h := http.Header{}
	h["session_id"] = []string{testConversationID}
	h.Set("Conversation_id", testConversationID)
	h.Set("X-Codex-Window-Id", testConversationID+":0")
	h.Set("X-Codex-Turn-Metadata", `{"session_id":"`+testConversationID+`","turn_id":"t1"}`)
	h.Set("X-Codex-Turn-State", "opaque-turn-state")
	h.Set("Authorization", "Bearer token")
	return h
}

func TestScopeHeadersFirstAccountUnchanged(t *testing.T) {
	store, _ := newTestScopeStore()
	h := codexTestHeaders()
	scopeCodexConversationHeaders(store, h, "account-a")
	want := codexTestHeaders()
	for key, values := range want {
		if got := h[key]; len(got) != 1 || got[0] != values[0] {
			t.Fatalf("header %s changed on first account: got %v want %v", key, got, values)
		}
	}
}

func TestScopeHeadersSecondAccountGetsOwnIdentityAndNoTurnState(t *testing.T) {
	store, _ := newTestScopeStore()
	scopeCodexConversationHeaders(store, codexTestHeaders(), "account-a")

	h := codexTestHeaders()
	scopeCodexConversationHeaders(store, h, "account-b")
	scoped := codexScopedConversationID(testConversationID, "account-b")
	if got := h["session_id"]; len(got) != 1 || got[0] != scoped {
		t.Fatalf("session_id = %v, want %s", got, scoped)
	}
	if got := h.Get("Conversation_id"); got != scoped {
		t.Fatalf("Conversation_id = %s, want %s", got, scoped)
	}
	if got := h.Get("X-Codex-Window-Id"); got != scoped+":0" {
		t.Fatalf("X-Codex-Window-Id = %s", got)
	}
	if got := h.Get("X-Codex-Turn-Metadata"); strings.Contains(got, testConversationID) || !strings.Contains(got, scoped) {
		t.Fatalf("X-Codex-Turn-Metadata still carries the first account's id: %s", got)
	}
	if got := h.Get("X-Codex-Turn-State"); got != "" {
		t.Fatalf("turn-state forwarded to a second account: %s", got)
	}
	if got := h.Get("Authorization"); got != "Bearer token" {
		t.Fatalf("Authorization changed: %s", got)
	}

	// The derivative is stable, so prompt caching keeps working on account B.
	again := codexTestHeaders()
	scopeCodexConversationHeaders(store, again, "account-b")
	if got := again["session_id"]; got[0] != scoped {
		t.Fatalf("scoped id not stable: %v", got)
	}
}

func TestScopeHeadersDropsTurnStateOnFirstAccountAfterFailover(t *testing.T) {
	store, _ := newTestScopeStore()
	scopeCodexConversationHeaders(store, codexTestHeaders(), "account-a")
	scopeCodexConversationHeaders(store, codexTestHeaders(), "account-b")

	back := codexTestHeaders()
	scopeCodexConversationHeaders(store, back, "account-a")
	if got := back["session_id"]; got[0] != testConversationID {
		t.Fatalf("first account lost its original id: %v", got)
	}
	if got := back.Get("X-Codex-Turn-State"); got != "" {
		t.Fatalf("turn-state possibly issued by account-b forwarded to account-a: %s", got)
	}
}

func TestScopeHeadersExpiresAfterTTL(t *testing.T) {
	store, clock := newTestScopeStore()
	scopeCodexConversationHeaders(store, codexTestHeaders(), "account-a")
	clock.now = clock.now.Add(codexConversationScopeTTL + time.Minute)
	h := codexTestHeaders()
	scopeCodexConversationHeaders(store, h, "account-b")
	if got := h["session_id"]; got[0] != testConversationID {
		t.Fatalf("expired entry still scoped: %v", got)
	}
}

func TestScopeDocRewritesPromptCacheKeyAndMetadata(t *testing.T) {
	store, _ := newTestScopeStore()
	body := `{"model":"m","prompt_cache_key":"` + testConversationID + `","client_metadata":{"x-codex-window-id":"` + testConversationID + `:2","ws_request_header_x-codex-turn-state":"opaque","n":1}}`

	first := ojson.NewDoc([]byte(body))
	scopeCodexConversationDoc(store, first, "account-a")
	if first.String() != body {
		t.Fatalf("first account payload changed: %s", first.String())
	}

	second := ojson.NewDoc([]byte(body))
	scopeCodexConversationDoc(store, second, "account-b")
	scoped := codexScopedConversationID(testConversationID, "account-b")
	if got := second.Get("prompt_cache_key").String(); got != scoped {
		t.Fatalf("prompt_cache_key = %s, want %s", got, scoped)
	}
	if got := second.Get("client_metadata.x-codex-window-id").String(); got != scoped+":2" {
		t.Fatalf("window id = %s", got)
	}
	if strings.Contains(second.String(), "turn-state") {
		t.Fatalf("turn-state metadata forwarded to second account: %s", second.String())
	}
	if got := second.Get("client_metadata.n").Int(); got != 1 {
		t.Fatalf("unrelated metadata lost: %s", second.String())
	}
}

func TestScopeIgnoresMissingAuthOrIdentity(t *testing.T) {
	store, _ := newTestScopeStore()
	h := codexTestHeaders()
	scopeCodexConversationHeaders(store, h, "")
	if h.Get("X-Codex-Turn-State") == "" {
		t.Fatal("headers changed without an auth id")
	}
	doc := ojson.NewDoc([]byte(`{"model":"m"}`))
	scopeCodexConversationDoc(store, doc, "account-a")
	if doc.String() != `{"model":"m"}` {
		t.Fatalf("payload without identity changed: %s", doc.String())
	}
}

func TestScopeStoreEvictsWhenFull(t *testing.T) {
	store, _ := newTestScopeStore()
	for i := 0; i < codexConversationScopeMaxEntries+10; i++ {
		store.scope(codexScopedConversationID("seed", string(rune(i))), "account-a")
	}
	if len(store.entries) > codexConversationScopeMaxEntries {
		t.Fatalf("store grew past its bound: %d", len(store.entries))
	}
}
