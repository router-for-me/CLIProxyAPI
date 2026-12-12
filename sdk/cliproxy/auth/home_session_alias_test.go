package auth

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type sessionAliasCaptureDispatcher struct {
	mu       sync.Mutex
	sessions []string
}

func (*sessionAliasCaptureDispatcher) HeartbeatOK() bool { return true }

func (d *sessionAliasCaptureDispatcher) RPopAuth(_ context.Context, _ string, sessionID string, _ http.Header, _ int) ([]byte, error) {
	d.mu.Lock()
	d.sessions = append(d.sessions, sessionID)
	d.mu.Unlock()
	return json.Marshal(homeAuthDispatchResponse{Auth: Auth{
		ID:       "home-session-alias-auth",
		Provider: "home-session-alias",
		Status:   StatusActive,
	}})
}

func (*sessionAliasCaptureDispatcher) AbortAmbiguousDispatch() {}

func (d *sessionAliasCaptureDispatcher) sessionIDs() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.sessions...)
}

func TestHomeSessionAliasCacheClearsWhenConfiguredTTLChanges(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	manager.SetConfig(&internalconfig.Config{
		Home:    internalconfig.HomeConfig{Enabled: true},
		Routing: internalconfig.RoutingConfig{SessionAffinityTTL: "1h"},
	})
	combined := cliproxyexecutor.Options{OriginalRequest: []byte(
		`{"conversation":{"id":"ttl-conversation"},"prompt_cache_key":"ttl-prompt"}`,
	)}
	conversationOnly := cliproxyexecutor.Options{OriginalRequest: []byte(
		`{"conversation":{"id":"ttl-conversation"}}`,
	)}
	if got := manager.homeDispatchSessionID(combined); got != "pck:ttl-prompt" {
		t.Fatalf("combined canonical = %q, want pck:ttl-prompt", got)
	}
	if got := manager.homeDispatchSessionID(conversationOnly); got != "pck:ttl-prompt" {
		t.Fatalf("conversation canonical before reload = %q, want existing prompt canonical", got)
	}

	manager.SetConfig(&internalconfig.Config{
		Home:    internalconfig.HomeConfig{Enabled: true},
		Routing: internalconfig.RoutingConfig{SessionAffinityTTL: "1m"},
	})
	if got := manager.homeDispatchSessionID(conversationOnly); got != "conv:ttl-conversation" {
		t.Fatalf("conversation canonical after TTL change = %q, want cleared alias cache", got)
	}
}

func TestHomeDispatchCanonicalizesPromptCacheAndConversationAliases(t *testing.T) {
	tests := []struct {
		name     string
		payloads []string
		want     string
	}{
		{
			name: "conversation then combined then prompt cache",
			payloads: []string{
				`{"conversation":{"id":"conversation-session"}}`,
				`{"conversation":{"id":"conversation-session"},"prompt_cache_key":"shared-cache-bucket"}`,
				`{"prompt_cache_key":"shared-cache-bucket"}`,
			},
			want: "conv:conversation-session",
		},
		{
			name: "prompt cache then combined then conversation",
			payloads: []string{
				`{"prompt_cache_key":"shared-cache-bucket"}`,
				`{"conversation":{"id":"conversation-session"},"prompt_cache_key":"shared-cache-bucket"}`,
				`{"conversation":{"id":"conversation-session"}}`,
			},
			want: "pck:shared-cache-bucket",
		},
		{
			name: "combined request establishes prompt cache primary",
			payloads: []string{
				`{"conversation":{"id":"conversation-session"},"prompt_cache_key":"shared-cache-bucket"}`,
				`{"conversation":{"id":"conversation-session"}}`,
				`{"prompt_cache_key":"shared-cache-bucket"}`,
			},
			want: "pck:shared-cache-bucket",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dispatcher := &sessionAliasCaptureDispatcher{}
			manager := newHomeSelectionTestManager(t, dispatcher)
			manager.RegisterExecutor(schedulerTestExecutor{provider: "home-session-alias"})

			for _, payload := range tt.payloads {
				selection, errSelection := manager.pickHomeDispatchSelection(context.Background(), "gpt-test", cliproxyexecutor.Options{
					OriginalRequest: []byte(payload),
				})
				if errSelection != nil {
					t.Fatalf("pickHomeDispatchSelection() error = %v", errSelection)
				}
				selection.End("test_complete")
			}

			got := dispatcher.sessionIDs()
			if len(got) != len(tt.payloads) {
				t.Fatalf("Home session IDs = %#v, want %d entries", got, len(tt.payloads))
			}
			for index, sessionID := range got {
				if sessionID != tt.want {
					t.Fatalf("Home session ID[%d] = %q, want %q; all=%#v", index, sessionID, tt.want, got)
				}
			}
		})
	}
}

func TestHomeSessionAliasCachePrimaryAccessRefreshesWholeAliasGroup(t *testing.T) {
	var cache homeSessionAliasCache
	now := time.Now()
	const primary = "pck:shared-cache-bucket"
	const fallback = "conv:conversation-session"

	if got := cache.canonical(primary, fallback, time.Minute, now); got != primary {
		t.Fatalf("initial canonical = %q, want %q", got, primary)
	}
	cache.mu.Lock()
	fallbackEntry := cache.entries[fallback]
	fallbackEntry.expiresAt = now.Add(-time.Second)
	cache.entries[fallback] = fallbackEntry
	cache.mu.Unlock()

	if got := cache.canonical(primary, "", time.Minute, now.Add(10*time.Second)); got != primary {
		t.Fatalf("primary-only canonical = %q, want %q", got, primary)
	}
	if got := cache.canonical(fallback, "", time.Minute, now.Add(20*time.Second)); got != primary {
		t.Fatalf("fallback canonical after active primary traffic = %q, want %q", got, primary)
	}
}

func TestHomeSessionAliasCacheSharedPromptKeyPreservesConversationAliases(t *testing.T) {
	var cache homeSessionAliasCache
	now := time.Now()
	const promptKey = "pck:shared-cache-bucket"
	const conversationA = "conv:conversation-a"
	const conversationB = "conv:conversation-b"

	if got := cache.canonical(promptKey, conversationA, time.Minute, now); got != promptKey {
		t.Fatalf("conversation A canonical = %q, want %q", got, promptKey)
	}
	if got := cache.canonical(promptKey, conversationB, time.Minute, now.Add(time.Second)); got != promptKey {
		t.Fatalf("conversation B canonical = %q, want %q", got, promptKey)
	}
	if got := cache.canonical(conversationA, "", time.Minute, now.Add(2*time.Second)); got != promptKey {
		t.Fatalf("conversation A alias canonical = %q, want %q", got, promptKey)
	}
	if got := cache.canonical(conversationB, "", time.Minute, now.Add(3*time.Second)); got != promptKey {
		t.Fatalf("conversation B alias canonical = %q, want %q", got, promptKey)
	}
}

func TestHomeSessionAliasCacheConversationIDContainingPromptMarkerRemainsStable(t *testing.T) {
	var cache homeSessionAliasCache
	now := time.Now()
	const promptKey = "pck:shared-cache-bucket"
	const conversation = "conv:a::pck:b"
	if got := cache.canonical(promptKey, conversation, time.Minute, now); got != promptKey {
		t.Fatalf("combined canonical = %q, want %q", got, promptKey)
	}
	if got := cache.canonical(conversation, "", time.Minute, now.Add(time.Second)); got != promptKey {
		t.Fatalf("conversation-only canonical = %q, want %q", got, promptKey)
	}
}

func TestHomeSessionAliasCacheSharedPromptKeyCapsStableAliasesByRecency(t *testing.T) {
	var cache homeSessionAliasCache
	now := time.Now()
	const promptKey = "pck:shared-cache-bucket"
	for index := 0; index < 128; index++ {
		conversation := fmt.Sprintf("conv:conversation-%03d", index)
		cache.canonical(promptKey, conversation, time.Minute, now.Add(time.Duration(index)*time.Second))
	}

	cache.mu.Lock()
	defer cache.mu.Unlock()
	if len(cache.entries) > 65 {
		t.Fatalf("home alias entries = %d, want one prompt key plus at most 64 stable aliases", len(cache.entries))
	}
	if _, ok := cache.entries["conv:conversation-127"]; !ok {
		t.Fatal("newest Home conversation alias was not retained")
	}
	if _, ok := cache.entries["conv:conversation-000"]; ok {
		t.Fatal("oldest Home conversation alias was retained after stable-alias cap")
	}
}

func TestHomeSessionAliasCacheRotatingPrimaryEvictsObsoleteAliases(t *testing.T) {
	var cache homeSessionAliasCache
	now := time.Now()
	const fallback = "conv:conversation-session"
	wantCanonical := "pck:cache-00"
	for index := 0; index < 16; index++ {
		primary := fmt.Sprintf("pck:cache-%02d", index)
		if got := cache.canonical(primary, fallback, time.Minute, now.Add(time.Duration(index)*time.Second)); got != wantCanonical {
			t.Fatalf("canonical at index %d = %q, want %q", index, got, wantCanonical)
		}
	}
	latest := "pck:cache-15"

	cache.mu.Lock()
	defer cache.mu.Unlock()
	if len(cache.entries) != 2 {
		t.Fatalf("home alias entries = %d, want only latest primary and fallback", len(cache.entries))
	}
	if _, ok := cache.entries[latest]; !ok {
		t.Fatalf("latest primary %q was not retained", latest)
	}
	if _, ok := cache.entries[fallback]; !ok {
		t.Fatalf("fallback %q was not retained", fallback)
	}
	if _, ok := cache.entries[wantCanonical]; ok {
		t.Fatalf("obsolete canonical alias %q was retained as a lookup key", wantCanonical)
	}
	if aliases := cache.entries[fallback].aliases; len(aliases) != 2 {
		t.Fatalf("home fallback alias group = %#v, want exactly two active identifiers", aliases)
	}
}

func TestHomeSessionAliasCacheDoesNotReconnectCompactedCanonicalAlias(t *testing.T) {
	var cache homeSessionAliasCache
	now := time.Now()
	const obsoletePrompt = "pck:cache-a"
	const currentPrompt = "pck:cache-b"
	const conversation = "conv:conversation-session"

	if got := cache.canonical(obsoletePrompt, conversation, time.Minute, now); got != obsoletePrompt {
		t.Fatalf("initial canonical = %q, want %q", got, obsoletePrompt)
	}
	if got := cache.canonical(currentPrompt, conversation, time.Minute, now.Add(time.Second)); got != obsoletePrompt {
		t.Fatalf("rotated canonical = %q, want stable %q", got, obsoletePrompt)
	}

	cache.mu.Lock()
	if _, ok := cache.entries[obsoletePrompt]; ok {
		cache.mu.Unlock()
		t.Fatalf("obsolete prompt alias %q remained live after compaction", obsoletePrompt)
	}
	cache.mu.Unlock()

	if got := cache.canonical(obsoletePrompt, "", time.Minute, now.Add(2*time.Second)); got != obsoletePrompt {
		t.Fatalf("obsolete prompt canonical = %q, want standalone %q", got, obsoletePrompt)
	}

	cache.mu.Lock()
	conversationEntry, conversationOK := cache.entries[conversation]
	currentEntry, currentOK := cache.entries[currentPrompt]
	_, obsoleteOK := cache.entries[obsoletePrompt]
	cache.mu.Unlock()
	if obsoleteOK {
		t.Fatalf("stale canonical %q replaced the live group", obsoletePrompt)
	}
	if !conversationOK || !currentOK || !sameHomeSessionAliasGroup(conversationEntry, currentEntry) {
		t.Fatalf("live aliases were disconnected: conversation=%#v current=%#v", conversationEntry, currentEntry)
	}
	if got := cache.canonical(conversation, "", time.Minute, now.Add(3*time.Second)); got != obsoletePrompt {
		t.Fatalf("live conversation canonical = %q, want %q", got, obsoletePrompt)
	}
}

func TestHomeSessionAliasCacheSoftLimitEvictsOldestTouchedGroup(t *testing.T) {
	var cache homeSessionAliasCache
	now := time.Now()
	const oldest = "session:zzzz-oldest"
	cache.canonical(oldest, "", time.Hour, now)
	for index := 0; index < homeSessionAliasSoftLimit; index++ {
		cache.canonical(fmt.Sprintf("session:%05d", index), "", time.Hour, now)
	}

	cache.mu.Lock()
	defer cache.mu.Unlock()
	if len(cache.entries) > homeSessionAliasSoftLimit {
		t.Fatalf("alias entries = %d, want at most %d", len(cache.entries), homeSessionAliasSoftLimit)
	}
	if _, ok := cache.entries[oldest]; ok {
		t.Fatalf("oldest insertion %q remained after incremental eviction", oldest)
	}
	if _, ok := cache.entries["session:00000"]; !ok {
		t.Fatal("newer insertion was evicted instead of the oldest group")
	}
}

func TestHomeSessionAliasCacheEnforcesSoftLimit(t *testing.T) {
	var cache homeSessionAliasCache
	now := time.Now()
	for i := 0; i < homeSessionAliasSoftLimit+32; i++ {
		cache.canonical(fmt.Sprintf("session:%05d", i), "", time.Hour, now.Add(time.Duration(i)*time.Nanosecond))
	}

	cache.mu.Lock()
	entryCount := len(cache.entries)
	_, oldestPresent := cache.entries["session:00000"]
	_, newestPresent := cache.entries[fmt.Sprintf("session:%05d", homeSessionAliasSoftLimit+31)]
	cache.mu.Unlock()
	if entryCount > homeSessionAliasSoftLimit {
		t.Fatalf("alias entries = %d, want at most %d", entryCount, homeSessionAliasSoftLimit)
	}
	if oldestPresent {
		t.Fatal("oldest alias remained after enforcing soft limit")
	}
	if !newestPresent {
		t.Fatal("newest alias was evicted while enforcing soft limit")
	}
}

func TestHomeDispatchSessionIDsExtractsParentSessionID(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	manager.SetConfig(&internalconfig.Config{
		Home:    internalconfig.HomeConfig{Enabled: true},
		Routing: internalconfig.RoutingConfig{SessionAffinityTTL: "1h"},
	})

	// 1. Root Claude session
	rootOpts := cliproxyexecutor.Options{
		Headers: http.Header{"X-Claude-Code-Session-Id": []string{"claude-root-1"}},
	}
	sessionID, parentID := manager.homeDispatchSessionIDs(rootOpts)
	if sessionID != "claude:claude-root-1" || parentID != "" {
		t.Fatalf("root session = (%q, %q), want (claude:claude-root-1, \"\")", sessionID, parentID)
	}

	// 2. Subagent Claude session
	subOpts := cliproxyexecutor.Options{
		Headers: http.Header{
			"X-Claude-Code-Session-Id": []string{"claude-root-1"},
			"X-Claude-Code-Agent-Id":   []string{"sub-checker"},
		},
	}
	subSessionID, subParentID := manager.homeDispatchSessionIDs(subOpts)
	if subSessionID != "claude:claude-root-1:agent:sub-checker" || subParentID != "claude:claude-root-1" {
		t.Fatalf("subagent session = (%q, %q), want (claude:claude-root-1:agent:sub-checker, claude:claude-root-1)", subSessionID, subParentID)
	}

	// 3. Pi slot session with parent
	piSubOpts := cliproxyexecutor.Options{
		Headers: http.Header{
			"X-Slot-Session-Id":   []string{"pi-slot-worker-1"},
			"X-Parent-Session-ID": []string{"pi-slot-main-0"},
		},
	}
	piSessionID, piParentID := manager.homeDispatchSessionIDs(piSubOpts)
	if piSessionID != "slot:pi-slot-worker-1" || piParentID != "slot:pi-slot-main-0" {
		t.Fatalf("pi subagent session = (%q, %q), want (slot:pi-slot-worker-1, slot:pi-slot-main-0)", piSessionID, piParentID)
	}

	// 4. LCP-derived session in metadata
	lcpOpts := cliproxyexecutor.Options{
		Metadata: map[string]any{
			cliproxyexecutor.CanonicalSessionIDMetadataKey: "lcp:v1:abc12345",
		},
	}
	lcpSessionID, lcpParentID := manager.homeDispatchSessionIDs(lcpOpts)
	if lcpSessionID != "lcp:v1:abc12345" || lcpParentID != "" {
		t.Fatalf("lcp session = (%q, %q), want (lcp:v1:abc12345, \"\")", lcpSessionID, lcpParentID)
	}
}

type hierarchyCaptureDispatcher struct {
	mu         sync.Mutex
	sessionIDs []string
	parentIDs  []string
}

func (*hierarchyCaptureDispatcher) HeartbeatOK() bool { return true }

func (d *hierarchyCaptureDispatcher) RPopAuth(context.Context, string, string, http.Header, int) ([]byte, error) {
	return nil, fmt.Errorf("unexpected fallback to legacy RPopAuth")
}

func (d *hierarchyCaptureDispatcher) RPopAuthWithSessionHierarchy(_ context.Context, _ string, sessionID string, parentSessionID string, _ http.Header, _ int, _ string, _ *int, _ []string, _ string) ([]byte, error) {
	d.mu.Lock()
	d.sessionIDs = append(d.sessionIDs, sessionID)
	d.parentIDs = append(d.parentIDs, parentSessionID)
	d.mu.Unlock()
	return json.Marshal(homeAuthDispatchResponse{Auth: Auth{
		ID:       "hierarchy-auth",
		Provider: "hierarchy-provider",
		Status:   StatusActive,
	}})
}

func (*hierarchyCaptureDispatcher) AbortAmbiguousDispatch() {}

func TestPickNextViaHomePassesParentSessionIDToHierarchyDispatcher(t *testing.T) {
	dispatcher := &hierarchyCaptureDispatcher{}
	oldCurrentHomeDispatcher := currentHomeDispatcher
	currentHomeDispatcher = func() homeAuthDispatcher { return dispatcher }
	t.Cleanup(func() { currentHomeDispatcher = oldCurrentHomeDispatcher })

	manager := NewManager(nil, nil, nil)
	manager.SetConfig(&internalconfig.Config{
		Home:    internalconfig.HomeConfig{Enabled: true},
		Routing: internalconfig.RoutingConfig{SessionAffinityTTL: "1h"},
	})
	manager.SetHomeExecutionRegistry(executionregistry.New())
	manager.RegisterExecutor(schedulerTestExecutor{provider: "hierarchy-provider"})

	subOpts := cliproxyexecutor.Options{
		Headers: http.Header{
			"X-Claude-Code-Session-Id": []string{"tree-parent-1"},
			"X-Claude-Code-Agent-Id":   []string{"worker-agent"},
		},
		OriginalRequest: []byte(`{"messages":[{"role":"user","content":"test"}]}`),
		Metadata:        map[string]any{},
	}

	auth, _, _, errPick := manager.pickNextViaHome(context.Background(), "test-model", subOpts, nil)
	if errPick != nil {
		t.Fatalf("pickNextViaHome() error = %v", errPick)
	}
	if auth == nil || auth.ID != "hierarchy-auth" {
		t.Fatalf("auth = %#v, want hierarchy-auth", auth)
	}

	dispatcher.mu.Lock()
	defer dispatcher.mu.Unlock()
	if len(dispatcher.sessionIDs) != 1 || dispatcher.sessionIDs[0] != "claude:tree-parent-1:agent:worker-agent" {
		t.Fatalf("dispatched sessionID = %v, want claude:tree-parent-1:agent:worker-agent", dispatcher.sessionIDs)
	}
	if len(dispatcher.parentIDs) != 1 || dispatcher.parentIDs[0] != "claude:tree-parent-1" {
		t.Fatalf("dispatched parentID = %v, want claude:tree-parent-1", dispatcher.parentIDs)
	}
}

func TestPickNextViaHomeNestedRequestSubagentHierarchy(t *testing.T) {
	dispatcher := &hierarchyCaptureDispatcher{}
	oldCurrentHomeDispatcher := currentHomeDispatcher
	currentHomeDispatcher = func() homeAuthDispatcher { return dispatcher }
	t.Cleanup(func() { currentHomeDispatcher = oldCurrentHomeDispatcher })

	manager := NewManager(nil, nil, nil)
	manager.SetConfig(&internalconfig.Config{
		Home:    internalconfig.HomeConfig{Enabled: true},
		Routing: internalconfig.RoutingConfig{SessionAffinityTTL: "1h"},
	})
	manager.SetHomeExecutionRegistry(executionregistry.New())
	manager.RegisterExecutor(schedulerTestExecutor{provider: "hierarchy-provider"})

	nestedSubOpts := cliproxyexecutor.Options{
		OriginalRequest: []byte(`{
			"request": {
				"sessionId": "root-home-session",
				"metadata": {
					"agent_id": "worker-subagent"
				}
			}
		}`),
		Metadata: map[string]any{},
	}

	auth, _, _, errPick := manager.pickNextViaHome(context.Background(), "test-model", nestedSubOpts, nil)
	if errPick != nil {
		t.Fatalf("pickNextViaHome() error = %v", errPick)
	}
	if auth == nil || auth.ID != "hierarchy-auth" {
		t.Fatalf("auth = %#v, want hierarchy-auth", auth)
	}

	dispatcher.mu.Lock()
	defer dispatcher.mu.Unlock()
	if len(dispatcher.sessionIDs) != 1 || dispatcher.sessionIDs[0] != "session:root-home-session:agent:worker-subagent" {
		t.Fatalf("dispatched sessionID = %v, want session:root-home-session:agent:worker-subagent", dispatcher.sessionIDs)
	}
	if len(dispatcher.parentIDs) != 1 || dispatcher.parentIDs[0] != "session:root-home-session" {
		t.Fatalf("dispatched parentID = %v, want session:root-home-session", dispatcher.parentIDs)
	}
}

func TestHomeDispatchSessionIDsExtractsParentFromHeaderPlusBody(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	manager.SetConfig(&internalconfig.Config{
		Home:    internalconfig.HomeConfig{Enabled: true},
		Routing: internalconfig.RoutingConfig{SessionAffinityTTL: "1h"},
	})

	// 1. Header session + Body parent_session_id
	opts := cliproxyexecutor.Options{
		Headers: http.Header{
			"X-Claude-Code-Session-Id": []string{"child-session-001"},
		},
		OriginalRequest: []byte(`{"parent_session_id":"parent-session-999"}`),
	}
	sessionID, parentID := manager.homeDispatchSessionIDs(opts)
	if sessionID != "claude:child-session-001" {
		t.Fatalf("sessionID = %q, want claude:child-session-001", sessionID)
	}
	if parentID != "claude:parent-session-999" {
		t.Fatalf("parentID = %q, want claude:parent-session-999", parentID)
	}

	// 2. Nested Claude metadata.user_id with parent_session_id
	nestedOpts := cliproxyexecutor.Options{
		OriginalRequest: []byte(`{
			"metadata": {
				"user_id": "{\"session_id\":\"child-session-002\",\"parent_session_id\":\"parent-session-888\",\"agent_id\":\"sub-agent-1\"}"
			}
		}`),
	}
	nestedSessionID, nestedParentID := manager.homeDispatchSessionIDs(nestedOpts)
	if nestedSessionID != "claude:child-session-002:agent:sub-agent-1" {
		t.Fatalf("nestedSessionID = %q, want claude:child-session-002:agent:sub-agent-1", nestedSessionID)
	}
	if nestedParentID != "claude:parent-session-888" {
		t.Fatalf("nestedParentID = %q, want claude:parent-session-888", nestedParentID)
	}

	// 3. LCP metadata prioritization over msg-hash fallback
	lcpOpts := cliproxyexecutor.Options{
		OriginalRequest: []byte(`{"messages":[{"role":"user","content":"hello world"}]}`),
		Metadata: map[string]any{
			cliproxyexecutor.CanonicalSessionIDMetadataKey: "lcp:v1:canonical-hash-xyz",
		},
	}
	lcpSessionID, lcpParentID := manager.homeDispatchSessionIDs(lcpOpts)
	if lcpSessionID != "lcp:v1:canonical-hash-xyz" {
		t.Fatalf("lcpSessionID = %q, want lcp:v1:canonical-hash-xyz (not msg-hash)", lcpSessionID)
	}
	if lcpParentID != "" {
		t.Fatalf("lcpParentID = %q, want empty", lcpParentID)
	}

	// 3b. LCP with metadata parent
	lcpForkOpts := cliproxyexecutor.Options{
		Metadata: map[string]any{
			cliproxyexecutor.CanonicalSessionIDMetadataKey: "lcp:v1:fork-child-xyz",
			cliproxyexecutor.ParentSessionIDMetadataKey:    "lcp:v1:parent-root-abc",
		},
	}
	lcpForkSessionID, lcpForkParentID := manager.homeDispatchSessionIDs(lcpForkOpts)
	if lcpForkSessionID != "lcp:v1:fork-child-xyz" || lcpForkParentID != "lcp:v1:parent-root-abc" {
		t.Fatalf("lcpFork = (%q, %q), want (lcp:v1:fork-child-xyz, lcp:v1:parent-root-abc)", lcpForkSessionID, lcpForkParentID)
	}

	// 3c. Self-referential parent is suppressed
	lcpSelfParentOpts := cliproxyexecutor.Options{
		Metadata: map[string]any{
			cliproxyexecutor.CanonicalSessionIDMetadataKey: "lcp:v1:same-session",
			cliproxyexecutor.ParentSessionIDMetadataKey:    "lcp:v1:same-session",
		},
	}
	selfSessionID, selfParentID := manager.homeDispatchSessionIDs(lcpSelfParentOpts)
	if selfSessionID != "lcp:v1:same-session" || selfParentID != "" {
		t.Fatalf("self-referential parent = (%q, %q), want (%q, empty)", selfSessionID, selfParentID, "lcp:v1:same-session")
	}

	// 4. Antigravity hierarchy
	agyOpts := cliproxyexecutor.Options{
		Headers: http.Header{
			"X-Http-Session-Id":   []string{"agy-child-101"},
			"X-Parent-Session-ID": []string{"agy-parent-100"},
		},
	}
	agySessionID, agyParentID := manager.homeDispatchSessionIDs(agyOpts)
	if agySessionID != "agy:agy-child-101" {
		t.Fatalf("agySessionID = %q, want agy:agy-child-101", agySessionID)
	}
	if agyParentID != "agy:agy-parent-100" {
		t.Fatalf("agyParentID = %q, want agy:agy-parent-100", agyParentID)
	}

	// 5. Gemini cachedContent hierarchy
	geminiOpts := cliproxyexecutor.Options{
		OriginalRequest: []byte(`{"cachedContent":"cache-child-201","parent_session_id":"cache-parent-200"}`),
	}
	geminiSessionID, geminiParentID := manager.homeDispatchSessionIDs(geminiOpts)
	if geminiSessionID != "geminicache:cache-child-201" {
		t.Fatalf("geminiSessionID = %q, want geminicache:cache-child-201", geminiSessionID)
	}
	if geminiParentID != "geminicache:cache-parent-200" {
		t.Fatalf("geminiParentID = %q, want geminicache:cache-parent-200", geminiParentID)
	}
}

func TestHomeDispatchSessionIDsNestedRequestSubagent(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	manager.SetConfig(&internalconfig.Config{
		Home:    internalconfig.HomeConfig{Enabled: true},
		Routing: internalconfig.RoutingConfig{SessionAffinityTTL: "1h"},
	})

	// 1. Nested request with sessionId and agent_id
	nestedAgentOpts := cliproxyexecutor.Options{
		OriginalRequest: []byte(`{
			"request": {
				"sessionId": "root",
				"metadata": {
					"agent_id": "worker"
				}
			}
		}`),
	}
	sessionID, parentID := manager.homeDispatchSessionIDs(nestedAgentOpts)
	if sessionID != "session:root:agent:worker" {
		t.Fatalf("sessionID = %q, want session:root:agent:worker", sessionID)
	}
	if parentID != "session:root" {
		t.Fatalf("parentID = %q, want session:root", parentID)
	}

	// 2. Nested request with sessionId and subagent_id
	nestedSubagentOpts := cliproxyexecutor.Options{
		OriginalRequest: []byte(`{
			"request": {
				"sessionId": "root",
				"metadata": {
					"subagent_id": "worker-sub"
				}
			}
		}`),
	}
	subSessionID, subParentID := manager.homeDispatchSessionIDs(nestedSubagentOpts)
	if subSessionID != "session:root:agent:worker-sub" {
		t.Fatalf("subSessionID = %q, want session:root:agent:worker-sub", subSessionID)
	}
	if subParentID != "session:root" {
		t.Fatalf("subParentID = %q, want session:root", subParentID)
	}
}

func TestHomeDispatchSessionIDsMatchesLCPCompaction(t *testing.T) {
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	defer selector.Stop()
	manager := NewManager(nil, selector, nil)

	compactedOpts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatGemini,
		OriginalRequest: []byte(`{"contents":[
			{"role":"user","parts":[{"text":"summary of turns 1-2"}]},
			{"role":"model","parts":[{"text":"ack 2"}]},
			{"role":"user","parts":[{"text":"turn 3"}]},
			{"role":"user","parts":[{"text":"turn 4"}]}
		]}`),
		Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey:             "caller-home-1",
			cliproxyexecutor.SessionAffinityProviderMetadataKey: "google",
			cliproxyexecutor.SessionAffinityModelMetadataKey:    "gemini-2.5-pro",
		},
	}

	namespace := lcpAffinityNamespace("google", "gemini-2.5-pro", compactedOpts.Metadata)
	initialTurns := []cliproxysession.CanonicalTurn{
		{Role: "user", Parts: []cliproxysession.CanonicalPart{{Kind: "text", Value: "turn 1"}}},
		{Role: "assistant", Parts: []cliproxysession.CanonicalPart{{Kind: "text", Value: "ack 1"}}},
		{Role: "user", Parts: []cliproxysession.CanonicalPart{{Kind: "text", Value: "turn 2"}}},
		{Role: "assistant", Parts: []cliproxysession.CanonicalPart{{Kind: "text", Value: "ack 2"}}},
		{Role: "user", Parts: []cliproxysession.CanonicalPart{{Kind: "text", Value: "turn 3"}}},
	}
	initialRes := selector.matcher.BindWithResult(namespace, initialTurns, "auth-home-parent")

	sessionID, parentSessionID := manager.homeDispatchSessionIDs(compactedOpts)
	if sessionID == "" {
		t.Fatal("homeDispatchSessionIDs returned empty sessionID for LCP compaction continuation")
	}
	if parentSessionID != initialRes.SessionID {
		t.Fatalf("parentSessionID = %q, want %q", parentSessionID, initialRes.SessionID)
	}
	if nodeKind, ok := compactedOpts.Metadata[cliproxyexecutor.NodeKindMetadataKey].(string); !ok || nodeKind != "compaction" {
		t.Fatalf("expected node_kind=compaction in metadata, got %v", compactedOpts.Metadata[cliproxyexecutor.NodeKindMetadataKey])
	}
	if isCompaction, ok := compactedOpts.Metadata[cliproxyexecutor.IsCompactionMetadataKey].(bool); !ok || !isCompaction {
		t.Fatalf("expected is_compaction=true in metadata, got %v", compactedOpts.Metadata[cliproxyexecutor.IsCompactionMetadataKey])
	}
}

func TestHomeDispatchSessionIDsMatchesLCPCompactionViaReportHomeResult(t *testing.T) {
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	defer selector.Stop()
	manager := NewManager(nil, selector, nil)

	// 1. Initial request in Home mode (without explicit session IDs).
	initialOpts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatGemini,
		OriginalRequest: []byte(`{"contents":[
			{"role":"user","parts":[{"text":"step 1"}]},
			{"role":"model","parts":[{"text":"ack 1"}]},
			{"role":"user","parts":[{"text":"step 2"}]},
			{"role":"model","parts":[{"text":"ack 2"}]},
			{"role":"user","parts":[{"text":"step 3"}]}
		]}`),
		Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey:             "caller-home-live",
			cliproxyexecutor.SessionAffinityProviderMetadataKey: "google",
			cliproxyexecutor.SessionAffinityModelMetadataKey:    "gemini-2.5-pro",
		},
	}
	initialAuth := &Auth{ID: "auth-home-live-1"}
	initialSessionID, _ := manager.homeDispatchSessionIDs(initialOpts)

	// 2. Report execution result via reportHomeResult (ephemeral Home dispatch result, not manual BindWithResult).
	manager.reportHomeResult(context.Background(), Result{
		AuthID:   initialAuth.ID,
		Provider: "google",
		Model:    "gemini-2.5-pro",
		Options:  initialOpts,
		Success:  true,
	}, initialAuth)

	// 3. Post-compaction request in Home mode.
	compactedOpts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatGemini,
		OriginalRequest: []byte(`{"contents":[
			{"role":"user","parts":[{"text":"<summary>Steps 1-2 compacted</summary>"}]},
			{"role":"model","parts":[{"text":"ack 2"}]},
			{"role":"user","parts":[{"text":"step 3"}]},
			{"role":"user","parts":[{"text":"step 4"}]}
		]}`),
		Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey:             "caller-home-live",
			cliproxyexecutor.SessionAffinityProviderMetadataKey: "google",
			cliproxyexecutor.SessionAffinityModelMetadataKey:    "gemini-2.5-pro",
		},
	}

	sessionID, parentSessionID := manager.homeDispatchSessionIDs(compactedOpts)
	if sessionID == "" {
		t.Fatal("homeDispatchSessionIDs returned empty sessionID for live Home compaction")
	}
	if initialSessionID != "" && parentSessionID != initialSessionID {
		t.Fatalf("parentSessionID = %q, want %q", parentSessionID, initialSessionID)
	}
	if nodeKind, ok := compactedOpts.Metadata[cliproxyexecutor.NodeKindMetadataKey].(string); !ok || nodeKind != "compaction" {
		t.Fatalf("expected node_kind=compaction in metadata, got %v", compactedOpts.Metadata[cliproxyexecutor.NodeKindMetadataKey])
	}
	if isCompaction, ok := compactedOpts.Metadata[cliproxyexecutor.IsCompactionMetadataKey].(bool); !ok || !isCompaction {
		t.Fatalf("expected is_compaction=true in metadata, got %v", compactedOpts.Metadata[cliproxyexecutor.IsCompactionMetadataKey])
	}

	// Verify that the initial placeholder "home-pending" was successfully updated to the real AuthID in the LCP matcher
	boundAuths, _, okLookup := selector.matcher.LookupSession(initialSessionID)
	if !okLookup || len(boundAuths) == 0 || boundAuths[0] != "auth-home-live-1" {
		t.Fatalf("expected initial session bound to auth-home-live-1 after reportHomeResult, got ok=%v auths=%v", okLookup, boundAuths)
	}
}

func TestHomeDispatchSessionIDsWithoutPresetProviderMetadata(t *testing.T) {
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	defer selector.Stop()
	manager := NewManager(nil, selector, nil)

	// 1. Initial request in Home mode without preset SessionAffinityProviderMetadataKey
	initialOpts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatGemini,
		OriginalRequest: []byte(`{"contents":[
			{"role":"user","parts":[{"text":"step A"}]},
			{"role":"model","parts":[{"text":"ack A"}]},
			{"role":"user","parts":[{"text":"step B"}]},
			{"role":"model","parts":[{"text":"ack B"}]},
			{"role":"user","parts":[{"text":"step C"}]}
		]}`),
		Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey:    "caller-home-inferred",
			cliproxyexecutor.RequestedModelMetadataKey: "gemini-2.5-pro",
		},
	}
	initialAuth := &Auth{ID: "auth-gemini-inferred-1"}
	initialSessionID, _ := manager.homeDispatchSessionIDs(initialOpts)

	// 2. Report result using the actual execution provider "gemini" (which canonicalizes to "gemini")
	manager.reportHomeResult(context.Background(), Result{
		AuthID:   initialAuth.ID,
		Provider: "gemini",
		Model:    "gemini-2.5-pro",
		Options:  initialOpts,
		Success:  true,
	}, initialAuth)

	// 3. Compacted continuation request without preset provider metadata
	compactedOpts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatGemini,
		OriginalRequest: []byte(`{"contents":[
			{"role":"user","parts":[{"text":"<summary>Steps A-B compacted</summary>"}]},
			{"role":"model","parts":[{"text":"ack B"}]},
			{"role":"user","parts":[{"text":"step C"}]},
			{"role":"user","parts":[{"text":"step D"}]}
		]}`),
		Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey:    "caller-home-inferred",
			cliproxyexecutor.RequestedModelMetadataKey: "gemini-2.5-pro",
		},
	}

	sessionID, parentSessionID := manager.homeDispatchSessionIDs(compactedOpts)
	if sessionID == "" {
		t.Fatal("homeDispatchSessionIDs returned empty sessionID")
	}
	if initialSessionID != "" && parentSessionID != initialSessionID {
		t.Fatalf("parentSessionID = %q, want %q", parentSessionID, initialSessionID)
	}
	if nodeKind, ok := compactedOpts.Metadata[cliproxyexecutor.NodeKindMetadataKey].(string); !ok || nodeKind != "compaction" {
		t.Fatalf("expected node_kind=compaction, got %v", compactedOpts.Metadata[cliproxyexecutor.NodeKindMetadataKey])
	}
}

type homeVertexDispatchStub struct {
	mu         sync.Mutex
	sessionIDs []string
	parentIDs  []string
}

func (*homeVertexDispatchStub) HeartbeatOK() bool { return true }

func (*homeVertexDispatchStub) RPopAuth(context.Context, string, string, http.Header, int) ([]byte, error) {
	return nil, fmt.Errorf("unexpected fallback to legacy RPopAuth")
}

func (d *homeVertexDispatchStub) RPopAuthWithSessionHierarchy(_ context.Context, _ string, sessionID string, parentSessionID string, _ http.Header, _ int, _ string, _ *int, _ []string, _ string) ([]byte, error) {
	d.mu.Lock()
	d.sessionIDs = append(d.sessionIDs, sessionID)
	d.parentIDs = append(d.parentIDs, parentSessionID)
	d.mu.Unlock()
	return json.Marshal(homeAuthDispatchResponse{Auth: Auth{
		ID:       "auth-home-vertex-1",
		Provider: "vertex",
		Status:   StatusActive,
	}})
}

func (*homeVertexDispatchStub) AbortAmbiguousDispatch() {}

func TestExecuteHomeLCPPreservesNamespaceAcrossVertexDispatch(t *testing.T) {
	dispatcher := &homeVertexDispatchStub{}
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	defer selector.Stop()

	manager := NewManager(nil, selector, nil)
	manager.SetConfig(&internalconfig.Config{
		Home:    internalconfig.HomeConfig{Enabled: true},
		Routing: internalconfig.RoutingConfig{SessionAffinityTTL: "1h"},
	})
	manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)
	manager.RegisterExecutor(schedulerTestExecutor{provider: "vertex"})

	payload := []byte(`{"contents":[
		{"role":"user","parts":[{"text":"home vertex turn 1"}]},
		{"role":"model","parts":[{"text":"ack 1"}]},
		{"role":"user","parts":[{"text":"home vertex turn 2"}]}
	]}`)
	opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatGemini,
		OriginalRequest: payload,
		Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey: "caller-home-vertex",
		},
	}
	_, errExec := manager.executeHome(context.Background(), []string{"vertex"}, cliproxyexecutor.Request{
		Model:   "gemini-2.5-pro",
		Payload: payload,
	}, opts, false)
	if errExec != nil {
		t.Fatalf("executeHome() error = %v", errExec)
	}

	dispatcher.mu.Lock()
	if len(dispatcher.sessionIDs) != 1 || dispatcher.sessionIDs[0] == "" {
		dispatcher.mu.Unlock()
		t.Fatalf("dispatched sessionIDs = %v, want 1 non-empty LCP session ID", dispatcher.sessionIDs)
	}
	initialSessionID := dispatcher.sessionIDs[0]
	dispatcher.mu.Unlock()

	boundAuths, ns, okLookup := selector.matcher.LookupSession(initialSessionID)
	if !okLookup || len(boundAuths) == 0 || boundAuths[0] != "auth-home-vertex-1" {
		t.Fatalf("LookupSession(%q) = (auths=%v, ns=%q, ok=%v), want auth-home-vertex-1 (not home-pending)", initialSessionID, boundAuths, ns, okLookup)
	}
}

type homeCaptureExecutor struct {
	schedulerTestExecutor
	mu          sync.Mutex
	onExecute   func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error)
	capturedOpt []cliproxyexecutor.Options
}

func (e *homeCaptureExecutor) Execute(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.mu.Lock()
	e.capturedOpt = append(e.capturedOpt, opts)
	fn := e.onExecute
	e.mu.Unlock()
	if fn != nil {
		return fn(ctx, auth, req, opts)
	}
	return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
}

func TestExecuteHomeLCPLateFailurePreservesNewerBinding(t *testing.T) {
	dispatcher := &homeVertexDispatchStub{}
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	defer selector.Stop()

	manager := NewManager(nil, selector, nil)
	manager.SetConfig(&internalconfig.Config{
		Home:    internalconfig.HomeConfig{Enabled: true},
		Routing: internalconfig.RoutingConfig{SessionAffinityTTL: "1h"},
	})
	manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)

	startedA := make(chan struct{})
	releaseA := make(chan struct{})
	executor := &homeCaptureExecutor{
		schedulerTestExecutor: schedulerTestExecutor{provider: "vertex"},
		onExecute: func(_ context.Context, _ *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			payload := string(req.Payload)
			if payload == `{"contents":[{"role":"user","parts":[{"text":"parent turn 1"}]},{"role":"model","parts":[{"text":"parent ack 1"}]},{"role":"user","parts":[{"text":"parent turn 2"}]},{"role":"model","parts":[{"text":"parent ack 2"}]},{"role":"user","parts":[{"text":"branch A slow fail"}]}]}` {
				close(startedA)
				<-releaseA
				return cliproxyexecutor.Response{}, &Error{Code: "rate_limit", HTTPStatus: http.StatusTooManyRequests}
			}
			return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
		},
	}
	manager.RegisterExecutor(executor)

	newOpts := func(payload []byte) cliproxyexecutor.Options {
		return cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatGemini,
			OriginalRequest: payload,
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey: "caller-home-gen",
			},
		}
	}

	// 1. Establish initial Home LCP binding on auth-home-vertex-1.
	basePayload := []byte(`{"contents":[{"role":"user","parts":[{"text":"parent turn 1"}]},{"role":"model","parts":[{"text":"parent ack 1"}]},{"role":"user","parts":[{"text":"parent turn 2"}]}]}`)
	if _, errBase := manager.executeHome(context.Background(), []string{"vertex"}, cliproxyexecutor.Request{
		Model:   "gemini-2.5-pro",
		Payload: basePayload,
	}, newOpts(basePayload), false); errBase != nil {
		t.Fatalf("base executeHome() error = %v", errBase)
	}

	dispatcher.mu.Lock()
	initialSessionID := dispatcher.sessionIDs[0]
	dispatcher.mu.Unlock()

	// 2. Start continuation A (matches parent prefix, full sequence not yet bound) and hold it in-flight.
	payloadA := []byte(`{"contents":[{"role":"user","parts":[{"text":"parent turn 1"}]},{"role":"model","parts":[{"text":"parent ack 1"}]},{"role":"user","parts":[{"text":"parent turn 2"}]},{"role":"model","parts":[{"text":"parent ack 2"}]},{"role":"user","parts":[{"text":"branch A slow fail"}]}]}`)
	doneA := make(chan error, 1)
	go func() {
		_, errA := manager.executeHome(context.Background(), []string{"vertex"}, cliproxyexecutor.Request{
			Model:   "gemini-2.5-pro",
			Payload: payloadA,
		}, newOpts(payloadA), false)
		doneA <- errA
	}()
	<-startedA

	// 3. While A is in-flight, continuation B matches the same parent and completes successfully.
	payloadB := []byte(`{"contents":[{"role":"user","parts":[{"text":"parent turn 1"}]},{"role":"model","parts":[{"text":"parent ack 1"}]},{"role":"user","parts":[{"text":"parent turn 2"}]},{"role":"model","parts":[{"text":"parent ack 2"}]},{"role":"user","parts":[{"text":"branch B fast ok"}]}]}`)
	if _, errB := manager.executeHome(context.Background(), []string{"vertex"}, cliproxyexecutor.Request{
		Model:   "gemini-2.5-pro",
		Payload: payloadB,
	}, newOpts(payloadB), false); errB != nil {
		t.Fatalf("continuation B executeHome() error = %v", errB)
	}

	// 4. Release A so its late 429 failure reports after B's newer binding was recorded.
	close(releaseA)
	if errA := <-doneA; errA == nil {
		t.Fatal("expected continuation A to return 429 error")
	}

	// 5. B's newer binding under initialSessionID must survive A's stale failure.
	boundAuths, ns, okLookup := selector.matcher.LookupSession(initialSessionID)
	if !okLookup || len(boundAuths) == 0 || boundAuths[0] != "auth-home-vertex-1" {
		t.Fatalf("LookupSession(%q) after stale failure = (auths=%v, ns=%q, ok=%v), want preserved auth-home-vertex-1", initialSessionID, boundAuths, ns, okLookup)
	}
}

func TestExecuteHomeLCPCompactionPreservesNodeKindInExecutorOptions(t *testing.T) {
	dispatcher := &homeVertexDispatchStub{}
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	defer selector.Stop()

	manager := NewManager(nil, selector, nil)
	manager.SetConfig(&internalconfig.Config{
		Home:    internalconfig.HomeConfig{Enabled: true},
		Routing: internalconfig.RoutingConfig{SessionAffinityTTL: "1h"},
	})
	manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)

	executor := &homeCaptureExecutor{
		schedulerTestExecutor: schedulerTestExecutor{provider: "vertex"},
	}
	manager.RegisterExecutor(executor)

	// 1. Initial 5-turn conversation in Home mode.
	initialPayload := []byte(`{"contents":[
		{"role":"user","parts":[{"text":"compact step 1"}]},
		{"role":"model","parts":[{"text":"compact ack 1"}]},
		{"role":"user","parts":[{"text":"compact step 2"}]},
		{"role":"model","parts":[{"text":"compact ack 2"}]},
		{"role":"user","parts":[{"text":"compact step 3"}]}
	]}`)
	initialOpts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatGemini,
		OriginalRequest: initialPayload,
		Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey: "caller-home-compact",
		},
	}
	if _, errInit := manager.executeHome(context.Background(), []string{"vertex"}, cliproxyexecutor.Request{
		Model:   "gemini-2.5-pro",
		Payload: initialPayload,
	}, initialOpts, false); errInit != nil {
		t.Fatalf("initial executeHome() error = %v", errInit)
	}

	dispatcher.mu.Lock()
	initialSessionID := dispatcher.sessionIDs[0]
	dispatcher.mu.Unlock()

	// 2. Post-compaction continuation via executeHome.
	compactedPayload := []byte(`{"contents":[
		{"role":"user","parts":[{"text":"<summary>Steps 1-2 compacted</summary>"}]},
		{"role":"model","parts":[{"text":"compact ack 2"}]},
		{"role":"user","parts":[{"text":"compact step 3"}]},
		{"role":"user","parts":[{"text":"compact step 4"}]}
	]}`)
	compactedOpts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatGemini,
		OriginalRequest: compactedPayload,
		Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey: "caller-home-compact",
		},
	}
	if _, errComp := manager.executeHome(context.Background(), []string{"vertex"}, cliproxyexecutor.Request{
		Model:   "gemini-2.5-pro",
		Payload: compactedPayload,
	}, compactedOpts, false); errComp != nil {
		t.Fatalf("compacted executeHome() error = %v", errComp)
	}

	executor.mu.Lock()
	if len(executor.capturedOpt) != 2 {
		count := len(executor.capturedOpt)
		executor.mu.Unlock()
		t.Fatalf("captured executor calls = %d, want 2", count)
	}
	gotExecOpts := executor.capturedOpt[1]
	executor.mu.Unlock()

	info, okInfo := cliproxysession.ExtractSessionInfo(gotExecOpts.Headers, gotExecOpts.OriginalRequest, gotExecOpts.Metadata)
	if !okInfo {
		t.Fatalf("ExtractSessionInfo(execOpts) returned ok=false, metadata=%#v", gotExecOpts.Metadata)
	}
	if !info.IsCompaction || info.IsFork || info.NodeKind != "compaction" || info.AgentName != "main" {
		t.Fatalf("ExtractSessionInfo(execOpts) = {IsCompaction:%v IsFork:%v NodeKind:%q AgentName:%q}, want compaction/non-fork/main", info.IsCompaction, info.IsFork, info.NodeKind, info.AgentName)
	}
	if info.ParentSessionID != initialSessionID {
		t.Fatalf("ExtractSessionInfo(execOpts).ParentSessionID = %q, want %q", info.ParentSessionID, initialSessionID)
	}
	if gotNodeKind, _ := gotExecOpts.Metadata[cliproxyexecutor.NodeKindMetadataKey].(string); gotNodeKind != "compaction" {
		t.Fatalf("execOpts.Metadata[NodeKind] = %q, want compaction", gotNodeKind)
	}
}

func TestHomeDispatchSessionIDsAliasesMessageHashTurn2InsteadOfParent(t *testing.T) {
	manager := NewManager(nil, nil, nil)
	manager.SetConfig(&internalconfig.Config{
		Home:    internalconfig.HomeConfig{Enabled: true},
		Routing: internalconfig.RoutingConfig{SessionAffinityTTL: "1h"},
	})

	turn1Opts := cliproxyexecutor.Options{
		OriginalRequest: []byte(`{"messages":[{"role":"user","content":"home msg hash turn 1"}]}`),
		Metadata:        map[string]any{},
	}
	session1, parent1 := manager.homeDispatchSessionIDs(turn1Opts)
	if session1 == "" || parent1 != "" {
		t.Fatalf("turn 1 homeDispatchSessionIDs() = (%q, %q), want (non-empty msg:*, empty)", session1, parent1)
	}

	turn2Opts := cliproxyexecutor.Options{
		OriginalRequest: []byte(`{"messages":[{"role":"user","content":"home msg hash turn 1"},{"role":"assistant","content":"home reply 1"},{"role":"user","content":"home msg hash turn 2"}]}`),
		Metadata:        map[string]any{},
	}
	session2, parent2 := manager.homeDispatchSessionIDs(turn2Opts)
	if session2 != session1 {
		t.Fatalf("turn 2 canonical session = %q, want aliased to turn 1 session %q", session2, session1)
	}
	if parent2 != "" {
		t.Fatalf("turn 2 parentSessionID = %q, want empty (message-hash continuation must not be treated as subagent)", parent2)
	}
}

func TestProviderFromSourceFormatSeparatesAntigravityFromGemini(t *testing.T) {
	cases := []struct {
		format sdktranslator.Format
		want   string
	}{
		{format: sdktranslator.FormatAntigravity, want: "antigravity"},
		{format: sdktranslator.FormatGemini, want: "google"},
		{format: sdktranslator.FormatClaude, want: "claude"},
		{format: sdktranslator.FormatInteractions, want: "devin"},
		{format: sdktranslator.FormatOpenAI, want: "openai"},
	}
	for _, tc := range cases {
		if got := providerFromSourceFormat(tc.format); got != tc.want {
			t.Errorf("providerFromSourceFormat(%q) = %q, want %q", tc.format, got, tc.want)
		}
	}
}

func TestResolveHomeDispatchSessionFormatAntigravityUsesWildcardLCPNamespace(t *testing.T) {
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	defer selector.Stop()
	manager := NewManager(nil, selector, nil)

	const callerScope = "caller-home-ag-wildcard"
	turn1Body := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"turn 1 inspect"}]},{"role":"model","parts":[{"text":"ack 1"}]},{"role":"user","parts":[{"text":"turn 2 plan"}]}]}}`)
	turn2Body := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"turn 1 inspect"}]},{"role":"model","parts":[{"text":"ack 1"}]},{"role":"user","parts":[{"text":"turn 2 plan"}]},{"role":"model","parts":[{"text":"ack 2"}]},{"role":"user","parts":[{"text":"turn 3 switch model"}]}]}}`)

	// Turn 1 uses FormatAntigravity without preset SessionAffinityProviderMetadataKey.
	turn1Opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: turn1Body,
		Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey:    callerScope,
			cliproxyexecutor.RequestedModelMetadataKey: "gemini-3-flash",
		},
	}
	res1 := manager.resolveHomeDispatchSession(turn1Opts)
	if res1.sessionID == "" {
		t.Fatal("turn 1 resolveHomeDispatchSession returned empty sessionID")
	}
	if gotProv := sessionMetadataString(turn1Opts.Metadata, cliproxyexecutor.SessionAffinityProviderMetadataKey); gotProv != "antigravity" {
		t.Fatalf("turn 1 inferred provider = %q, want antigravity", gotProv)
	}

	agWildcardNS := lcpAffinityNamespace("antigravity", "gemini-3-flash", turn1Opts.Metadata)
	geminiModelNS := lcpAffinityNamespace("gemini", "gemini-3-flash", turn1Opts.Metadata)
	if agWildcardNS != "lcp:v1::antigravity::*::"+callerScope {
		t.Fatalf("agWildcardNS = %q, want lcp:v1::antigravity::*::%s", agWildcardNS, callerScope)
	}
	fps1, minLen1, tail1, env1 := selector.matcher.PrepareExt(cliproxysession.ExtractCanonicalTurns(turn1Opts.SourceFormat, turn1Opts.OriginalRequest))
	if _, okAG := selector.matcher.PeekFingerprintsWithContext(agWildcardNS, fps1, tail1, env1, minLen1); !okAG {
		t.Fatalf("expected FormatAntigravity home dispatch to bind wildcard namespace %q", agWildcardNS)
	}
	if _, okGem := selector.matcher.PeekFingerprintsWithContext(geminiModelNS, fps1, tail1, env1, minLen1); okGem {
		t.Fatalf("FormatAntigravity home dispatch must not bind gemini namespace %q", geminiModelNS)
	}

	// Bind execution result to auth-ag-home-1 on Model A.
	auth1 := &Auth{ID: "auth-ag-home-1", Provider: "antigravity", Status: StatusActive}
	manager.reportHomeResult(context.Background(), Result{
		AuthID:   auth1.ID,
		Provider: "antigravity",
		Model:    "gemini-3-flash",
		Options:  turn1Opts,
		Success:  true,
	}, auth1)

	// Turn 2 switches models (claude-sonnet-4-6) still using FormatAntigravity without preset provider.
	// Wildcard antigravity::* namespace must match Turn 1's binding and session ID.
	turn2Opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		OriginalRequest: turn2Body,
		Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey:    callerScope,
			cliproxyexecutor.RequestedModelMetadataKey: "claude-sonnet-4-6",
		},
	}
	res2 := manager.resolveHomeDispatchSession(turn2Opts)
	if res2.matchedLCPAuthID != auth1.ID {
		t.Fatalf("turn 2 matchedLCPAuthID = %q, want %q via antigravity::* wildcard namespace", res2.matchedLCPAuthID, auth1.ID)
	}
	if res2.sessionID != res1.sessionID {
		t.Fatalf("turn 2 sessionID = %q, want %q", res2.sessionID, res1.sessionID)
	}
	if gotProv := sessionMetadataString(turn2Opts.Metadata, cliproxyexecutor.SessionAffinityProviderMetadataKey); gotProv != "antigravity" {
		t.Fatalf("turn 2 inferred provider = %q, want antigravity", gotProv)
	}

	// Confirm FormatGemini remains model-scoped under gemini and does not share antigravity::*.
	gemOpts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatGemini,
		OriginalRequest: []byte(`{"contents":[{"role":"user","parts":[{"text":"gemini-only turn"}]}]}`),
		Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey:             "caller-home-gemini-only",
			cliproxyexecutor.SessionAffinityProviderMetadataKey: "gemini",
			cliproxyexecutor.RequestedModelMetadataKey:          "gemini-2.5-pro",
		},
	}
	gemRes := manager.resolveHomeDispatchSession(gemOpts)
	if gemRes.sessionID == "" {
		t.Fatal("FormatGemini resolveHomeDispatchSession returned empty sessionID")
	}
	if gotProv := sessionMetadataString(gemOpts.Metadata, cliproxyexecutor.SessionAffinityProviderMetadataKey); gotProv != "gemini" {
		t.Fatalf("FormatGemini inferred provider = %q, want gemini", gotProv)
	}
}
