package helps

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
)

// Codex clients tie every request of a conversation together with the same
// identifiers (prompt_cache_key, session_id, conversation_id, thread ids, turn
// metadata) and replay the opaque x-codex-turn-state that the backend issued
// for the previous turn. When the proxy moves a conversation to a different
// account (failover, quota rebind, pool rotation), forwarding those values
// unchanged presents one ChatGPT user's conversation, and a turn-state minted
// for that user, under another user's credentials. The native Codex client
// never does that.
//
// Conversation scoping keeps each identifier on one account. The first
// account that carries an identifier keeps it unchanged, so single-account
// traffic is untouched. Every other account receives a stable per-account
// derivative, which keeps prompt caching working per account. Once an
// identifier has been served by more than one account, x-codex-turn-state is
// dropped for it, because the client cannot tell which account issued the
// turn-state it holds.

const (
	codexConversationScopeTTL        = 24 * time.Hour
	codexConversationScopeMaxEntries = 65536
)

type codexConversationScopeEntry struct {
	firstAuthID string
	shared      bool
	seen        time.Time
}

type codexConversationScopeStore struct {
	mu      sync.Mutex
	entries map[string]*codexConversationScopeEntry
	now     func() time.Time
}

var codexConversationScopes = newCodexConversationScopeStore(time.Now)

func newCodexConversationScopeStore(now func() time.Time) *codexConversationScopeStore {
	return &codexConversationScopeStore{entries: make(map[string]*codexConversationScopeEntry), now: now}
}

// scope returns the identifier to send for authID and whether the identifier
// has been carried by more than one account.
func (s *codexConversationScopeStore) scope(id string, authID string) (string, bool) {
	id = strings.TrimSpace(id)
	authID = strings.TrimSpace(authID)
	if id == "" || authID == "" {
		return id, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	entry := s.entries[id]
	if entry != nil && now.Sub(entry.seen) > codexConversationScopeTTL {
		entry = nil
	}
	if entry == nil {
		s.evictLocked(now)
		entry = &codexConversationScopeEntry{firstAuthID: authID}
		s.entries[id] = entry
	}
	entry.seen = now
	if entry.firstAuthID == authID {
		return id, entry.shared
	}
	entry.shared = true
	return codexScopedConversationID(id, authID), true
}

func (s *codexConversationScopeStore) evictLocked(now time.Time) {
	if len(s.entries) < codexConversationScopeMaxEntries {
		return
	}
	for id, entry := range s.entries {
		if now.Sub(entry.seen) > codexConversationScopeTTL {
			delete(s.entries, id)
		}
	}
	for id := range s.entries {
		if len(s.entries) < codexConversationScopeMaxEntries {
			return
		}
		delete(s.entries, id)
	}
}

func codexScopedConversationID(id string, authID string) string {
	identity := strings.Join([]string{"cli-proxy-api", "codex", "conversation-scope", id, authID}, "\x00")
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(identity)).String()
}

// codexConversationIdentityKeys are header names (and client_metadata keys)
// whose values identify a conversation or thread.
var codexConversationIdentityKeys = map[string]struct{}{
	"session_id":               {},
	"session-id":               {},
	"conversation_id":          {},
	"conversation-id":          {},
	"thread_id":                {},
	"thread-id":                {},
	"x-codex-parent-thread-id": {},
}

func isCodexConversationIdentityKey(key string) bool {
	_, ok := codexConversationIdentityKeys[strings.ToLower(strings.TrimSpace(key))]
	return ok
}

func isCodexTurnStateKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	return strings.Contains(lower, "turn-state") || strings.Contains(lower, "turn_state")
}

type codexConversationRewrite struct {
	replacements map[string]string
	shared       bool
}

func (r *codexConversationRewrite) add(store *codexConversationScopeStore, value string, authID string) {
	value = strings.TrimSpace(value)
	if value == "" {
		return
	}
	scoped, shared := store.scope(value, authID)
	if shared {
		r.shared = true
	}
	if scoped != value {
		if r.replacements == nil {
			r.replacements = make(map[string]string)
		}
		r.replacements[value] = scoped
	}
}

func (r *codexConversationRewrite) apply(value string) string {
	for original, scoped := range r.replacements {
		if strings.Contains(value, original) {
			value = strings.ReplaceAll(value, original, scoped)
		}
	}
	return value
}

// ScopeCodexConversationDoc scopes the conversation identifiers in an upstream
// Codex Responses payload to authID. Call it before payload rules are applied.
func ScopeCodexConversationDoc(doc *ojson.Doc, authID string) {
	scopeCodexConversationDoc(codexConversationScopes, doc, authID)
}

func scopeCodexConversationDoc(store *codexConversationScopeStore, doc *ojson.Doc, authID string) {
	if doc == nil || doc.Len() == 0 || strings.TrimSpace(authID) == "" {
		return
	}
	var rewrite codexConversationRewrite
	cacheKey := doc.Get("prompt_cache_key")
	if cacheKey.Type == ojson.String {
		rewrite.add(store, cacheKey.String(), authID)
	}
	metadata := doc.Get("client_metadata")
	if metadata.IsObject() {
		metadata.ForEach(func(key, value ojson.Result) bool {
			if value.Type == ojson.String && isCodexConversationIdentityKey(key.String()) {
				rewrite.add(store, value.String(), authID)
			}
			return true
		})
	}
	if cacheKey.Type == ojson.String {
		if scoped := rewrite.apply(cacheKey.String()); scoped != cacheKey.String() {
			_ = doc.Set("prompt_cache_key", scoped)
		}
	}
	if !metadata.IsObject() || (len(rewrite.replacements) == 0 && !rewrite.shared) {
		return
	}
	var builder strings.Builder
	changed := false
	builder.WriteByte('{')
	first := true
	metadata.ForEach(func(key, value ojson.Result) bool {
		if rewrite.shared && isCodexTurnStateKey(key.String()) {
			changed = true
			return true
		}
		raw := value.Raw
		if value.Type == ojson.String {
			if scoped := rewrite.apply(value.String()); scoped != value.String() {
				if encoded, errMarshal := json.Marshal(scoped); errMarshal == nil {
					raw = string(encoded)
					changed = true
				}
			}
		}
		if !first {
			builder.WriteByte(',')
		}
		first = false
		builder.WriteString(key.Raw)
		builder.WriteByte(':')
		builder.WriteString(raw)
		return true
	})
	builder.WriteByte('}')
	if changed {
		_ = doc.SetRaw("client_metadata", builder.String())
	}
}

// ScopeCodexConversationHeaders scopes the conversation identifiers in upstream
// Codex request headers to authID and drops x-codex-turn-state once the
// conversation has been carried by more than one account. Call it after the
// proxy has assembled its own and the client's headers, and before operator
// header rules are applied.
func ScopeCodexConversationHeaders(headers http.Header, authID string) {
	scopeCodexConversationHeaders(codexConversationScopes, headers, authID)
}

func scopeCodexConversationHeaders(store *codexConversationScopeStore, headers http.Header, authID string) {
	if len(headers) == 0 || strings.TrimSpace(authID) == "" {
		return
	}
	var rewrite codexConversationRewrite
	for key, values := range headers {
		if !isCodexConversationIdentityKey(key) {
			continue
		}
		for _, value := range values {
			rewrite.add(store, value, authID)
		}
	}
	if rewrite.shared {
		for key := range headers {
			if isCodexTurnStateKey(key) {
				delete(headers, key)
			}
		}
	}
	if len(rewrite.replacements) == 0 {
		return
	}
	for key, values := range headers {
		if strings.EqualFold(key, "Authorization") {
			continue
		}
		for i, value := range values {
			values[i] = rewrite.apply(value)
		}
	}
}
