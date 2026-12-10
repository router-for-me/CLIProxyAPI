package helps

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestAntigravityAgentEnvelopeStickyUsedClaudeFlags(t *testing.T) {
	auth := &cliproxyauth.Auth{
		ID:       t.Name(),
		Provider: "antigravity",
		Metadata: map[string]any{"project_id": "proj-sticky"},
	}

	// Turn 1: Claude model + incoming used_claude_conservative="true".
	doc1 := ojson.NewDocString(`{
		"requestType": "agent",
		"request": {
			"labels": {
				"used_claude_conservative": "true"
			},
			"contents": [{"role": "user", "parts": [{"text": "plan with claude"}]}]
		}
	}`)
	ApplyAntigravityAgentEnvelope(doc1, auth, "sess-sticky-1", "claude-sonnet-5-5-high", "MODEL_CLAUDE_55")
	for key, want := range map[string]string{
		"used_claude":              "true",
		"used_claude_conservative": "true",
		"used_non_gemini_model":    "true",
	} {
		if got := doc1.Get("request.labels." + key).String(); got != want {
			t.Fatalf("turn 1 request.labels.%s = %q, want %q", key, got, want)
		}
	}

	// Turn 2: Same session switches to Gemini without incoming used_claude* flags.
	// All three flags must remain sticky "true" and never revert to "false".
	doc2 := ojson.NewDocString(`{
		"requestType": "agent",
		"request": {
			"contents": [
				{"role": "user", "parts": [{"text": "plan with claude"}]},
				{"role": "model", "parts": [{"text": "done"}]},
				{"role": "user", "parts": [{"text": "continue with gemini"}]}
			]
		}
	}`)
	ApplyAntigravityAgentEnvelope(doc2, auth, "sess-sticky-1", "gemini-4-hydrogen-high", "MODEL_GEMINI_4H")
	for key, want := range map[string]string{
		"used_claude":              "true",
		"used_claude_conservative": "true",
		"used_non_gemini_model":    "true",
	} {
		if got := doc2.Get("request.labels." + key).String(); got != want {
			t.Fatalf("turn 2 request.labels.%s = %q, want %q (sticky flag regressed)", key, got, want)
		}
	}

	// Turn 3: Fresh Gemini-only session carrying incoming used_claude_conservative="true"
	// must NOT overwrite incoming "true" with "false".
	doc3 := ojson.NewDocString(`{
		"requestType": "agent",
		"request": {
			"labels": {
				"used_claude_conservative": "true",
				"bad:key": "drop-me",
				"trace_tag": "a:b:c"
			},
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}]
		}
	}`)
	ApplyAntigravityAgentEnvelope(doc3, auth, "sess-sticky-2", "gemini-4-hydrogen-high", "")
	if got := doc3.Get("request.labels.used_claude_conservative").String(); got != "true" {
		t.Fatalf("incoming used_claude_conservative overwritten: got %q, want %q", got, "true")
	}
	if doc3.Get("request.labels." + ojson.Escape("bad:key")).Exists() {
		t.Fatalf("label key containing colon was not removed: %s", doc3.Get("request.labels").Raw)
	}
	if got := doc3.Get("request.labels.trace_tag").String(); strings.Contains(got, ":") {
		t.Fatalf("label value containing colon was not sanitized: %q", got)
	}
}

func TestAntigravityCustomAgentEnvelopeAnd14LabelOrder(t *testing.T) {
	auth := &cliproxyauth.Auth{
		ID:       t.Name(),
		Provider: "antigravity",
		Metadata: map[string]any{"project_id": "proj-custom-agent"},
	}
	doc := ojson.NewDocString(`{
		"enabledCreditTypes": ["GOOGLE_ONE_AI"],
		"userPromptId": "prompt-1",
		"requestType": "custom_agent",
		"userAgent": "antigravity",
		"model": "gemini-4-hydrogen-high",
		"project": "proj-custom-agent",
		"request": {
			"continuationToken": "cont-1",
			"safetySettings": [{"category": "HARM_CATEGORY_HATE_SPEECH", "threshold": "BLOCK_NONE"}],
			"toolConfig": {"functionCallingConfig": {"mode": "AUTO"}},
			"sessionId": "sess-subagent-1",
			"labels": {
				"subagent_type": "coder",
				"siloed": "true",
				"prompt_cache_keep_alive": "false",
				"parent_cascade_id": "parent-cascade-1",
				"last_execution_id": "exec-99"
			},
			"contents": [{"role": "user", "parts": [{"text": "run worker"}]}]
		}
	}`)

	ApplyAntigravityAgentEnvelope(doc, auth, "sess-subagent-1", "gemini-4-hydrogen-high", "MODEL_GEMINI_4H")

	requestID := doc.Get("requestId").String()
	segments := strings.Split(requestID, "/")
	if len(segments) != 5 || segments[0] != "custom_agent" || segments[4] != "1" {
		t.Fatalf("unexpected custom_agent requestId = %q", requestID)
	}
	if _, errParse := uuid.Parse(segments[1]); errParse != nil {
		t.Fatalf("invalid cascade uuid in requestId %q: %v", requestID, errParse)
	}
	if stamp, errParse := strconv.ParseInt(segments[2], 10, 64); errParse != nil || stamp <= 0 {
		t.Fatalf("invalid timestamp in requestId %q: %v", requestID, errParse)
	}
	if _, errParse := uuid.Parse(segments[3]); errParse != nil {
		t.Fatalf("invalid trajectory uuid in requestId %q: %v", requestID, errParse)
	}

	serialized := SerializeAntigravityPayload(doc, true)
	parsed := ojson.ParseBytes(serialized)

	var gotEnvelopeKeys []string
	parsed.ForEach(func(k, _ ojson.Result) bool {
		gotEnvelopeKeys = append(gotEnvelopeKeys, k.Str)
		return true
	})
	wantEnvelopeKeys := []string{
		"project", "requestId", "request", "model", "userAgent", "requestType", "userPromptId", "enabledCreditTypes",
	}
	if !slices.Equal(gotEnvelopeKeys, wantEnvelopeKeys) {
		t.Fatalf("envelope key order = %v, want %v", gotEnvelopeKeys, wantEnvelopeKeys)
	}

	var gotRequestKeys []string
	parsed.Get("request").ForEach(func(k, _ ojson.Result) bool {
		gotRequestKeys = append(gotRequestKeys, k.Str)
		return true
	})
	wantRequestKeys := []string{
		"contents", "labels", "sessionId", "toolConfig", "safetySettings", "continuationToken",
	}
	if !slices.Equal(gotRequestKeys, wantRequestKeys) {
		t.Fatalf("request key order = %v, want %v", gotRequestKeys, wantRequestKeys)
	}

	var gotLabelKeys []string
	parsed.Get("request.labels").ForEach(func(k, _ ojson.Result) bool {
		gotLabelKeys = append(gotLabelKeys, k.Str)
		return true
	})
	wantLabelKeys := []string{
		"cascade_id",
		"last_execution_id",
		"last_step_index",
		"model_enum",
		"parent_cascade_id",
		"prompt_cache_keep_alive",
		"request_id",
		"root_cascade_id",
		"siloed",
		"subagent_type",
		"trajectory_id",
		"used_claude",
		"used_claude_conservative",
		"used_non_gemini_model",
	}
	if !slices.Equal(gotLabelKeys, wantLabelKeys) {
		t.Fatalf("request.labels key order = %v, want %v", gotLabelKeys, wantLabelKeys)
	}
}

func TestShouldPromoteAntigravitySubagentRequestTypeDoc(t *testing.T) {
	cases := []struct {
		name string
		doc  *ojson.Doc
		want bool
	}{
		{name: "nil doc", doc: nil, want: false},
		{name: "no labels", doc: ojson.NewDocString(`{"request":{"contents":[]}}`), want: false},
		{name: "same root and cascade", doc: ojson.NewDocString(`{"request":{"labels":{"cascade_id":"c-1","root_cascade_id":"c-1"}}}`), want: false},
		{name: "distinct root and cascade", doc: ojson.NewDocString(`{"request":{"labels":{"cascade_id":"c-child","root_cascade_id":"c-root"}}}`), want: true},
		{name: "root set and cascade omitted", doc: ojson.NewDocString(`{"request":{"labels":{"root_cascade_id":"c-root"}}}`), want: true},
		{name: "parent_cascade_id only without root_cascade_id", doc: ojson.NewDocString(`{"request":{"labels":{"cascade_id":"c-child","parent_cascade_id":"c-parent"}}}`), want: true},
		{name: "same parent and cascade", doc: ojson.NewDocString(`{"request":{"labels":{"cascade_id":"c-1","parent_cascade_id":"c-1"}}}`), want: false},
		{name: "parent set and cascade omitted", doc: ojson.NewDocString(`{"request":{"labels":{"parent_cascade_id":"c-parent"}}}`), want: true},
		{name: "raw comparison before colon sanitization", doc: ojson.NewDocString(`{"request":{"labels":{"cascade_id":"a-b","root_cascade_id":"a:b"}}}`), want: true},
		{name: "raw parent comparison before colon sanitization", doc: ojson.NewDocString(`{"request":{"labels":{"cascade_id":"a-b","parent_cascade_id":"a:b"}}}`), want: true},
		{name: "top-level labels fallback", doc: ojson.NewDocString(`{"labels":{"root_cascade_id":"c-root","cascade_id":"c-child"}}`), want: true},
		{name: "top-level labels parent_cascade_id fallback", doc: ojson.NewDocString(`{"labels":{"parent_cascade_id":"c-parent","cascade_id":"c-child"}}`), want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ShouldPromoteAntigravitySubagentRequestTypeDoc(tc.doc); got != tc.want {
				t.Fatalf("ShouldPromoteAntigravitySubagentRequestTypeDoc() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestApplyAntigravityAgentEnvelopePreservesRootCascadeAndDistinctCascade(t *testing.T) {
	auth := &cliproxyauth.Auth{
		ID:       t.Name(),
		Provider: "antigravity",
		Metadata: map[string]any{"project_id": "proj-sub"},
	}
	// Establish parent session first to capture its cascade_id.
	parentDoc := ojson.NewDocString(`{"requestType":"agent","request":{"contents":[{"role":"user","parts":[{"text":"parent"}]}]}}`)
	ApplyAntigravityAgentEnvelope(parentDoc, auth, "shared-sess", "gemini-4-hydrogen-high", "")
	parentCascade := parentDoc.Get("request.labels.cascade_id").String()
	if parentCascade == "" {
		t.Fatal("expected non-empty parent cascade_id")
	}

	// Subagent sharing the same session with only root_cascade_id equal to parentCascade
	// must preserve root_cascade_id and receive a strictly distinct cascade_id.
	subDoc := ojson.NewDocString(`{"requestType":"custom_agent","request":{"labels":{"root_cascade_id":"` + parentCascade + `"},"contents":[{"role":"user","parts":[{"text":"child"}]}]}}`)
	ApplyAntigravityAgentEnvelope(subDoc, auth, "shared-sess", "gemini-4-hydrogen-high", "")
	if gotRoot := subDoc.Get("request.labels.root_cascade_id").String(); gotRoot != parentCascade {
		t.Fatalf("root_cascade_id = %q, want %q", gotRoot, parentCascade)
	}
	if gotChild := subDoc.Get("request.labels.cascade_id").String(); gotChild == "" || gotChild == parentCascade {
		t.Fatalf("subagent cascade_id = %q, want non-empty distinct from %q", gotChild, parentCascade)
	}

	// Subagent sharing the same session with only parent_cascade_id equal to
	// parentCascade must also preserve parent_cascade_id and receive a strictly
	// distinct cascade_id.
	parentOnlySubDoc := ojson.NewDocString(`{"requestType":"custom_agent","request":{"labels":{"parent_cascade_id":"` + parentCascade + `"},"contents":[{"role":"user","parts":[{"text":"child-parent-only"}]}]}}`)
	ApplyAntigravityAgentEnvelope(parentOnlySubDoc, auth, "shared-sess", "gemini-4-hydrogen-high", "")
	if gotParent := parentOnlySubDoc.Get("request.labels.parent_cascade_id").String(); gotParent != parentCascade {
		t.Fatalf("parent_cascade_id = %q, want %q", gotParent, parentCascade)
	}
	if gotChild := parentOnlySubDoc.Get("request.labels.cascade_id").String(); gotChild == "" || gotChild == parentCascade {
		t.Fatalf("parent-only subagent cascade_id = %q, want non-empty distinct from %q", gotChild, parentCascade)
	}
}

func TestAntigravityKeepaliveDoesNotMutateSessionLastMillis(t *testing.T) {
	auth := &cliproxyauth.Auth{
		ID:       t.Name(),
		Provider: "antigravity",
		Metadata: map[string]any{"project_id": "proj-ka-millis"},
	}

	// Normal turn initializes antigravityAgentSession and records lastMillis.
	normalDoc := ojson.NewDocString(`{
		"requestType": "agent",
		"request": {
			"contents": [{"role": "user", "parts": [{"text": "turn 1"}]}]
		}
	}`)
	ApplyAntigravityAgentEnvelope(normalDoc, auth, "sess-ka-millis", "gemini-4-hydrogen-high", "")

	key := antigravityAgentSessionKey{
		authID:     auth.ID,
		sessionID:  "sess-ka-millis",
		grantScope: antigravityAgentGrantScope(auth),
	}
	session, ok := antigravityAgentSessions.Get(key)
	if !ok || session == nil {
		t.Fatal("expected normal turn to create antigravityAgentSession")
	}
	session.mu.Lock()
	beforeMillis := session.lastMillis
	beforeUsedClaude := session.usedClaude
	session.mu.Unlock()

	// Keepalive ping must NOT increment session.lastMillis or mutate sticky flags.
	kaDoc := ojson.NewDocString(`{
		"requestType": "agent",
		"request": {
			"labels": {
				"prompt_cache_keep_alive": "true",
				"request_id": "traj-ka-keepalive-1"
			},
			"contents": [{"role": "user", "parts": [{"text": "."}]}]
		}
	}`)
	ApplyAntigravityAgentEnvelope(kaDoc, auth, "sess-ka-millis", "claude-sonnet-5-5-high", "")

	session.mu.Lock()
	afterMillis := session.lastMillis
	afterUsedClaude := session.usedClaude
	session.mu.Unlock()

	if afterMillis != beforeMillis {
		t.Fatalf("keepalive mutated session.lastMillis: before=%d after=%d", beforeMillis, afterMillis)
	}
	if afterUsedClaude != beforeUsedClaude {
		t.Fatalf("keepalive mutated session.usedClaude: before=%v after=%v", beforeUsedClaude, afterUsedClaude)
	}
}

func TestAntigravityKeepalivePeekDoesNotPromoteAgentSessionLRU(t *testing.T) {
	antigravityAgentOwnershipMu.Lock()
	prevSessions := antigravityAgentSessions
	prevActiveOwners := antigravityActiveSessionOwners
	antigravityAgentSessions = newAntigravityAgentSessionsLRU(2)
	antigravityActiveSessionOwners = make(map[string]antigravityActiveOwnerEntry)
	antigravityAgentOwnershipMu.Unlock()
	t.Cleanup(func() {
		antigravityAgentOwnershipMu.Lock()
		antigravityAgentSessions = prevSessions
		antigravityActiveSessionOwners = prevActiveOwners
		antigravityAgentOwnershipMu.Unlock()
	})

	auth := &cliproxyauth.Auth{
		ID:       t.Name(),
		Provider: "antigravity",
		Metadata: map[string]any{"project_id": "proj-ka-lru"},
	}
	normal := func(sessionID string) {
		doc := ojson.NewDocString(`{"requestType":"agent","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		ApplyAntigravityAgentEnvelope(doc, auth, sessionID, "gemini-4-hydrogen-high", "")
	}
	normal("sess-lru-1")
	normal("sess-lru-2")

	// Keepalive on sess-lru-1 must Peek without promoting it ahead of sess-lru-2.
	kaDoc := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"prompt_cache_keep_alive":"true","request_id":"traj-keepalive-1"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
	ApplyAntigravityAgentEnvelope(kaDoc, auth, "sess-lru-1", "gemini-4-hydrogen-high", "")

	// Inserting sess-lru-3 must evict sess-lru-1 (the oldest normal session), NOT sess-lru-2.
	normal("sess-lru-3")

	key1 := antigravityAgentSessionKey{authID: auth.ID, sessionID: "sess-lru-1", grantScope: antigravityAgentGrantScope(auth)}
	key2 := antigravityAgentSessionKey{authID: auth.ID, sessionID: "sess-lru-2", grantScope: antigravityAgentGrantScope(auth)}
	if _, ok := antigravityAgentSessions.Peek(key1); ok {
		t.Fatal("keepalive unexpectedly promoted sess-lru-1 in antigravityAgentSessions LRU")
	}
	if _, ok := antigravityAgentSessions.Peek(key2); !ok {
		t.Fatal("expected sess-lru-2 to remain in antigravityAgentSessions LRU")
	}
}

func TestAntigravityCustomAgentRequestIDMatchesClientSuppliedCascadeAndTrajectory(t *testing.T) {
	auth := &cliproxyauth.Auth{
		ID:       t.Name(),
		Provider: "antigravity",
		Metadata: map[string]any{"project_id": "proj-custom-ids"},
	}
	const (
		clientCascade    = "11111111-2222-3333-4444-555555555555"
		clientTrajectory = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	)
	doc := ojson.NewDocString(`{
		"requestType": "custom_agent",
		"request": {
			"labels": {
				"cascade_id": "` + clientCascade + `",
				"trajectory_id": "` + clientTrajectory + `",
				"parent_cascade_id": "99999999-8888-7777-6666-555555555555",
				"root_cascade_id": "99999999-8888-7777-6666-555555555555"
			},
			"contents": [
				{"role": "user", "parts": [{"text": "step 1"}]},
				{"role": "model", "parts": [{"text": "reply 1"}]},
				{"role": "user", "parts": [{"text": "step 2"}]}
			]
		}
	}`)

	ApplyAntigravityAgentEnvelope(doc, auth, "sess-custom-ids", "gemini-4-hydrogen-high", "MODEL_GEMINI_4H")

	requestID := doc.Get("requestId").String()
	segments := strings.Split(requestID, "/")
	if len(segments) != 5 {
		t.Fatalf("requestId = %q, want 5 slash-separated segments", requestID)
	}
	if segments[0] != "custom_agent" {
		t.Fatalf("requestId[0] = %q, want custom_agent", segments[0])
	}
	if segments[1] != clientCascade || doc.Get("request.labels.cascade_id").String() != clientCascade {
		t.Fatalf("cascade mismatch: requestId[1]=%q label=%q want=%q", segments[1], doc.Get("request.labels.cascade_id").String(), clientCascade)
	}
	if stamp, errParse := strconv.ParseInt(segments[2], 10, 64); errParse != nil || stamp <= 0 {
		t.Fatalf("requestId[2] timestamp = %q, err=%v", segments[2], errParse)
	}
	if segments[3] != clientTrajectory || doc.Get("request.labels.trajectory_id").String() != clientTrajectory {
		t.Fatalf("trajectory mismatch: requestId[3]=%q label=%q want=%q", segments[3], doc.Get("request.labels.trajectory_id").String(), clientTrajectory)
	}
	if segments[4] != "2" {
		t.Fatalf("requestId[4] step = %q, want 2", segments[4])
	}
	if gotReqID := doc.Get("request.labels.request_id").String(); gotReqID != clientTrajectory+"-1" {
		t.Fatalf("request.labels.request_id = %q, want %q", gotReqID, clientTrajectory+"-1")
	}
	if gotRoot := doc.Get("request.labels.root_cascade_id").String(); gotRoot != "99999999-8888-7777-6666-555555555555" {
		t.Fatalf("request.labels.root_cascade_id = %q, want parent root preserved", gotRoot)
	}
}

func TestAntigravityAgentEnvelopeTrimsIncomingCascadeAndTrajectoryLabels(t *testing.T) {
	auth := &cliproxyauth.Auth{
		ID:       t.Name(),
		Provider: "antigravity",
		Metadata: map[string]any{"project_id": "proj-trim-labels"},
	}
	doc := ojson.NewDocString(`{
		"requestType": "custom_agent",
		"request": {
			"labels": {
				"cascade_id": "  casc-trim-1  ",
				"trajectory_id": "\ttraj-trim-2\n"
			},
			"contents": [
				{"role": "user", "parts": [{"text": "hello"}]}
			]
		}
	}`)

	ApplyAntigravityAgentEnvelope(doc, auth, "sess-trim-labels", "gemini-4-hydrogen-high", "MODEL_GEMINI_4H")

	if got := doc.Get("request.labels.cascade_id").String(); got != "casc-trim-1" {
		t.Fatalf("request.labels.cascade_id = %q, want %q", got, "casc-trim-1")
	}
	if got := doc.Get("request.labels.trajectory_id").String(); got != "traj-trim-2" {
		t.Fatalf("request.labels.trajectory_id = %q, want %q", got, "traj-trim-2")
	}
	segments := strings.Split(doc.Get("requestId").String(), "/")
	if len(segments) != 5 {
		t.Fatalf("requestId = %q, want 5 segments", doc.Get("requestId").String())
	}
	if segments[1] != "casc-trim-1" || segments[3] != "traj-trim-2" {
		t.Fatalf("requestId segments = %v, want cascade=%q trajectory=%q", segments, "casc-trim-1", "traj-trim-2")
	}
}

func TestIsAntigravityAnthropicModel(t *testing.T) {
	t.Parallel()

	cases := []struct {
		model string
		want  bool
	}{
		{model: "claude-sonnet-4-6", want: true},
		{model: "CLAUDE-OPUS-5-5-XHIGH", want: true},
		{model: "fable-5-1", want: true},
		{model: "models/fable-5-5(high)", want: true},
		{model: "opus-4-7", want: true},
		{model: "sonnet-5-5-xhigh", want: true},
		{model: "haiku-4-5", want: true},
		{model: "anthropic/custom-model", want: true},
		{model: "anthropic/custom-gpt", want: true},
		{model: "publishers/anthropic/models/custom", want: true},
		{model: "provider:opus-4-6", want: false},
		{model: "gemini-3-pro", want: false},
		{model: "gemini-4-carbon-high", want: false},
		{model: "gpt-5.4", want: false},
		{model: "glm-5", want: false},
		{model: "kimi-k2", want: false},
		{model: "fable", want: false},
		{model: "my-opus-model", want: false},
		{model: "", want: false},
	}
	for _, tc := range cases {
		if got := IsAntigravityAnthropicModel(tc.model); got != tc.want {
			t.Errorf("IsAntigravityAnthropicModel(%q) = %v, want %v", tc.model, got, tc.want)
		}
	}
}

func TestAntigravityAgentEnvelopeHub2360WireParity(t *testing.T) {
	t.Run("used_claude_conservative is strict monotonic superset for fable/claude models", func(t *testing.T) {
		auth := &cliproxyauth.Auth{
			ID:       t.Name(),
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-used-claude"},
		}
		// Turn 1: pure Gemini -> both false.
		doc1 := ojson.NewDocString(`{"requestType":"agent","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		ApplyAntigravityAgentEnvelope(doc1, auth, "sess-monotonic-claude", "gemini-4-carbon-high", "MODEL_GEMINI_4C")
		if doc1.Get("request.labels.used_claude").String() != "false" || doc1.Get("request.labels.used_claude_conservative").String() != "false" {
			t.Fatalf("turn1 pure gemini labels: used_claude=%q used_claude_conservative=%q, want false/false",
				doc1.Get("request.labels.used_claude").String(), doc1.Get("request.labels.used_claude_conservative").String())
		}

		// Turn 2: switch to fable-5-1 (Anthropic) -> both latch true.
		doc2 := ojson.NewDocString(`{"requestType":"agent","request":{"contents":[{"role":"user","parts":[{"text":"turn2"}]}]}}`)
		ApplyAntigravityAgentEnvelope(doc2, auth, "sess-monotonic-claude", "fable-5-1", "MODEL_FABLE_51")
		if doc2.Get("request.labels.used_claude").String() != "true" || doc2.Get("request.labels.used_claude_conservative").String() != "true" {
			t.Fatalf("turn2 fable-5-1 labels: used_claude=%q used_claude_conservative=%q, want true/true",
				doc2.Get("request.labels.used_claude").String(), doc2.Get("request.labels.used_claude_conservative").String())
		}

		// Turn 3: switch back to Gemini -> both stay monotonically true.
		doc3 := ojson.NewDocString(`{"requestType":"agent","request":{"contents":[{"role":"user","parts":[{"text":"turn3"}]}]}}`)
		ApplyAntigravityAgentEnvelope(doc3, auth, "sess-monotonic-claude", "gemini-4-carbon-high", "MODEL_GEMINI_4C")
		if doc3.Get("request.labels.used_claude").String() != "true" || doc3.Get("request.labels.used_claude_conservative").String() != "true" {
			t.Fatalf("turn3 back-to-gemini labels: used_claude=%q used_claude_conservative=%q, want true/true",
				doc3.Get("request.labels.used_claude").String(), doc3.Get("request.labels.used_claude_conservative").String())
		}

		// Keepalive ping on a fresh session carrying incoming used_claude=true reflects conservative=true without mutating cache.
		docKA := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"prompt_cache_keep_alive":"true","used_claude":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
		ApplyAntigravityAgentEnvelope(docKA, auth, "sess-ka-fresh-monotonic", "gemini-4-carbon-high", "MODEL_GEMINI_4C")
		if docKA.Get("request.labels.used_claude_conservative").String() != "true" {
			t.Fatalf("keepalive used_claude_conservative = %q, want true", docKA.Get("request.labels.used_claude_conservative").String())
		}
	})

	t.Run("subagent_type replaces colons with underscore while other labels use hyphen", func(t *testing.T) {
		auth := &cliproxyauth.Auth{
			ID:       t.Name(),
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-colon-subagent"},
		}
		doc := ojson.NewDocString(`{
			"requestType": "custom_agent",
			"request": {
				"labels": {
					"subagent_type": "code:worker:v2",
					"trace_tag": "a:b:c"
				},
				"contents": [{"role": "user", "parts": [{"text": "hi"}]}]
			}
		}`)
		ApplyAntigravityAgentEnvelope(doc, auth, "sess-colon-subagent", "gemini-4-hydrogen-high", "MODEL_GEMINI_4H")
		if got := doc.Get("request.labels.subagent_type").String(); got != "code_worker_v2" {
			t.Fatalf("subagent_type = %q, want code_worker_v2", got)
		}
		if got := doc.Get("request.labels.trace_tag").String(); got != "a-b-c" {
			t.Fatalf("trace_tag = %q, want a-b-c", got)
		}
	})

	t.Run("X-Aicode-Request-Id populates request_id when empty without overwriting existing", func(t *testing.T) {
		auth := &cliproxyauth.Auth{
			ID:       t.Name(),
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-aicode-reqid"},
		}
		docEmpty := ojson.NewDocString(`{
			"requestType": "agent",
			"request": {
				"labels": {"X-Aicode-Request-Id": "aicode-req-999"},
				"contents": [{"role": "user", "parts": [{"text": "hi"}]}]
			}
		}`)
		ApplyAntigravityAgentEnvelope(docEmpty, auth, "sess-aicode-reqid-1", "gemini-4-carbon-high", "MODEL_GEMINI_4C")
		if got := docEmpty.Get("request.labels.request_id").String(); got != "aicode-req-999" {
			t.Fatalf("request_id = %q, want aicode-req-999", got)
		}

		docExisting := ojson.NewDocString(`{
			"requestType": "agent",
			"request": {
				"labels": {"X-Aicode-Request-Id": "aicode-req-999", "request_id": "explicit-req-1"},
				"contents": [{"role": "user", "parts": [{"text": "hi"}]}]
			}
		}`)
		ApplyAntigravityAgentEnvelope(docExisting, auth, "sess-aicode-reqid-2", "gemini-4-carbon-high", "MODEL_GEMINI_4C")
		if got := docExisting.Get("request.labels.request_id").String(); got != "explicit-req-1" {
			t.Fatalf("request_id = %q, want explicit-req-1 preserved", got)
		}
	})

	t.Run("request.sessionId equals HashAntigravitySessionID(effectiveCascade) and isolates cross-account failover", func(t *testing.T) {
		authA := &cliproxyauth.Auth{
			ID:       t.Name() + "-A",
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-A"},
		}
		authB := &cliproxyauth.Auth{
			ID:       t.Name() + "-B",
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-B"},
		}
		nativeCascade := "8c72a1d0-aaaa-4bbb-8ccc-111111111111"
		nativeRoot := "8c72a1d0-0000-4000-8000-000000000000"
		nativeTraj := "9d83b2e1-dddd-4eee-8fff-222222222222"
		makeNativeDoc := func() *ojson.Doc {
			return ojson.NewDocString(`{
				"requestType": "custom_agent",
				"requestId": "custom_agent/` + nativeCascade + `/1700000000000/` + nativeTraj + `/1",
				"request": {
					"sessionId": "stale-client-session",
					"labels": {
						"cascade_id": "` + nativeCascade + `",
						"root_cascade_id": "` + nativeRoot + `",
						"parent_cascade_id": "` + nativeRoot + `",
						"trajectory_id": "` + nativeTraj + `",
						"request_id": "` + nativeTraj + `-1"
					},
					"contents": [{"role": "user", "parts": [{"text": "hello"}]}]
				}
			}`)
		}

		// Account A claims native cascade/trajectory and enforces sessionId == Hash(cascade_id).
		docA := makeNativeDoc()
		ApplyAntigravityAgentEnvelope(docA, authA, "sess-failover-A", "gemini-4-carbon-high", "MODEL_GEMINI_4C")
		cascA := docA.Get("request.labels.cascade_id").String()
		sessA := docA.Get("request.sessionId").String()
		if cascA != nativeCascade {
			t.Fatalf("authA cascade_id = %q, want %q", cascA, nativeCascade)
		}
		if wantSessA := HashAntigravitySessionID([]byte(cascA)); sessA != wantSessA {
			t.Fatalf("authA request.sessionId = %q, want Hash(%q) = %q", sessA, cascA, wantSessA)
		}

		// Failover to Account B with the same incoming native labels must NOT leak Account A's UUIDs.
		docB1 := makeNativeDoc()
		ApplyAntigravityAgentEnvelope(docB1, authB, "sess-failover-B", "gemini-4-carbon-high", "MODEL_GEMINI_4C")
		cascB1 := docB1.Get("request.labels.cascade_id").String()
		rootB1 := docB1.Get("request.labels.root_cascade_id").String()
		parentB1 := docB1.Get("request.labels.parent_cascade_id").String()
		trajB1 := docB1.Get("request.labels.trajectory_id").String()
		sessB1 := docB1.Get("request.sessionId").String()
		reqIDB1 := docB1.Get("requestId").String()
		labelReqIDB1 := docB1.Get("request.labels.request_id").String()

		if cascB1 == nativeCascade || trajB1 == nativeTraj || rootB1 == nativeRoot || parentB1 == nativeRoot {
			t.Fatalf("authB leaked Account A IDs: casc=%q root=%q parent=%q traj=%q", cascB1, rootB1, parentB1, trajB1)
		}
		if strings.Contains(reqIDB1, nativeCascade) || strings.Contains(reqIDB1, nativeTraj) {
			t.Fatalf("authB requestId leaked Account A IDs: %q", reqIDB1)
		}
		if strings.Contains(labelReqIDB1, nativeTraj) {
			t.Fatalf("authB request.labels.request_id leaked Account A trajectory: %q", labelReqIDB1)
		}
		if wantSessB1 := HashAntigravitySessionID([]byte(cascB1)); sessB1 != wantSessB1 {
			t.Fatalf("authB request.sessionId = %q, want Hash(%q) = %q", sessB1, cascB1, wantSessB1)
		}
		if sessB1 == sessA {
			t.Fatalf("authB request.sessionId %q collided with authA", sessB1)
		}

		// Turn 2 on Account B stays correlated on Account B's remapped cascade/trajectory.
		docB2 := makeNativeDoc()
		ApplyAntigravityAgentEnvelope(docB2, authB, "sess-failover-B", "gemini-4-carbon-high", "MODEL_GEMINI_4C")
		if docB2.Get("request.labels.cascade_id").String() != cascB1 || docB2.Get("request.labels.trajectory_id").String() != trajB1 {
			t.Fatalf("authB turn 2 drifted: casc=%q want %q, traj=%q want %q",
				docB2.Get("request.labels.cascade_id").String(), cascB1,
				docB2.Get("request.labels.trajectory_id").String(), trajB1)
		}
		if docB2.Get("request.sessionId").String() != sessB1 {
			t.Fatalf("authB turn 2 sessionId = %q, want %q", docB2.Get("request.sessionId").String(), sessB1)
		}
	})
}

func TestAntigravityAgentEnvelopeReviewFixes(t *testing.T) {
	t.Run("atomic ownership claim prevents two racing accounts from both emitting raw UUID", func(t *testing.T) {
		for iter := 0; iter < 64; iter++ {
			rawCascade := "race-casc-" + strconv.Itoa(iter)
			rawTraj := "race-traj-" + strconv.Itoa(iter)
			authA := &cliproxyauth.Auth{ID: "race-auth-a-" + rawCascade, Provider: "antigravity", Metadata: map[string]any{"project_id": "p"}}
			authB := &cliproxyauth.Auth{ID: "race-auth-b-" + rawCascade, Provider: "antigravity", Metadata: map[string]any{"project_id": "p"}}
			docA := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"cascade_id":"` + rawCascade + `","root_cascade_id":"` + rawCascade + `","trajectory_id":"` + rawTraj + `"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
			docB := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"cascade_id":"` + rawCascade + `","root_cascade_id":"` + rawCascade + `","trajectory_id":"` + rawTraj + `"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)

			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				ApplyAntigravityAgentEnvelope(docA, authA, "race-sess-a-"+rawCascade, "gemini-4-carbon-high", "MODEL_GEMINI_4C")
			}()
			go func() {
				defer wg.Done()
				<-start
				ApplyAntigravityAgentEnvelope(docB, authB, "race-sess-b-"+rawCascade, "gemini-4-carbon-high", "MODEL_GEMINI_4C")
			}()
			close(start)
			wg.Wait()

			cascA := docA.Get("request.labels.cascade_id").String()
			cascB := docB.Get("request.labels.cascade_id").String()
			trajA := docA.Get("request.labels.trajectory_id").String()
			trajB := docB.Get("request.labels.trajectory_id").String()
			if cascA == rawCascade && cascB == rawCascade {
				t.Fatalf("iter %d: BOTH racing accounts emitted raw cascade_id %q", iter, rawCascade)
			}
			if trajA == rawTraj && trajB == rawTraj {
				t.Fatalf("iter %d: BOTH racing accounts emitted raw trajectory_id %q", iter, rawTraj)
			}
			if cascA != rawCascade && cascB != rawCascade {
				t.Fatalf("iter %d: NEITHER racing account claimed raw cascade_id %q (got A=%q B=%q)", iter, rawCascade, cascA, cascB)
			}
		}
	})

	t.Run("Account A persists accepted native cascade across omitted-label Turn 2 and preserves it on A->B->A return", func(t *testing.T) {
		authA := &cliproxyauth.Auth{ID: t.Name() + "-A", Provider: "antigravity", Metadata: map[string]any{"project_id": "proj-a"}}
		authB := &cliproxyauth.Auth{ID: t.Name() + "-B", Provider: "antigravity", Metadata: map[string]any{"project_id": "proj-b"}}
		const (
			nativeCasc = "aaaaaaaa-1111-4222-8333-444444444444"
			nativeTraj = "bbbbbbbb-1111-4222-8333-444444444444"
		)

		// Turn 1 on Account A accepts native cascade_id & trajectory_id.
		docA1 := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"cascade_id":"` + nativeCasc + `","root_cascade_id":"` + nativeCasc + `","trajectory_id":"` + nativeTraj + `"},"contents":[{"role":"user","parts":[{"text":"t1"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docA1, authA, "sess-cont-A", "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		sessA1 := docA1.Get("request.sessionId").String()
		if docA1.Get("request.labels.cascade_id").String() != nativeCasc || docA1.Get("request.labels.trajectory_id").String() != nativeTraj {
			t.Fatalf("turn 1 on A did not accept native IDs: casc=%q traj=%q", docA1.Get("request.labels.cascade_id").String(), docA1.Get("request.labels.trajectory_id").String())
		}

		// Turn 2 on Account A omits labels -> MUST retain Account A's accepted cascade_id, trajectory_id, and sessionId!
		docA2 := ojson.NewDocString(`{"requestType":"agent","request":{"contents":[{"role":"user","parts":[{"text":"t1"}]},{"role":"model","parts":[{"text":"r1"}]},{"role":"user","parts":[{"text":"t2"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docA2, authA, "sess-cont-A", "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		if got := docA2.Get("request.labels.cascade_id").String(); got != nativeCasc {
			t.Fatalf("turn 2 omitted-label cascade_id = %q, want %q", got, nativeCasc)
		}
		if got := docA2.Get("request.labels.trajectory_id").String(); got != nativeTraj {
			t.Fatalf("turn 2 omitted-label trajectory_id = %q, want %q", got, nativeTraj)
		}
		if got := docA2.Get("request.sessionId").String(); got != sessA1 {
			t.Fatalf("turn 2 omitted-label sessionId = %q, want %q", got, sessA1)
		}

		// Failover to Account B (forceFailover=true) -> MUST remap away from native IDs.
		docB := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"cascade_id":"` + nativeCasc + `","root_cascade_id":"` + nativeCasc + `","trajectory_id":"` + nativeTraj + `"},"contents":[{"role":"user","parts":[{"text":"t3"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docB, authB, "sess-cont-B", "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		if docB.Get("request.labels.cascade_id").String() == nativeCasc || docB.Get("request.labels.trajectory_id").String() == nativeTraj {
			t.Fatalf("failover B leaked Account A IDs: casc=%q traj=%q", docB.Get("request.labels.cascade_id").String(), docB.Get("request.labels.trajectory_id").String())
		}

		// Return to Account A even with forceFailover=true -> MUST preserve Account A's owned cascade & sessionId!
		docA3 := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"cascade_id":"` + nativeCasc + `","root_cascade_id":"` + nativeCasc + `","trajectory_id":"` + nativeTraj + `"},"contents":[{"role":"user","parts":[{"text":"t4"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docA3, authA, "sess-cont-A", "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		if got := docA3.Get("request.labels.cascade_id").String(); got != nativeCasc {
			t.Fatalf("A->B->A return cascade_id = %q, want %q", got, nativeCasc)
		}
		if got := docA3.Get("request.labels.trajectory_id").String(); got != nativeTraj {
			t.Fatalf("A->B->A return trajectory_id = %q, want %q", got, nativeTraj)
		}
		if got := docA3.Get("request.sessionId").String(); got != sessA1 {
			t.Fatalf("A->B->A return sessionId = %q, want %q", got, sessA1)
		}
	})

	t.Run("unified parent/child cascade remap on Account B preserves parent.cascade_id == child.parent_cascade_id == child.root_cascade_id", func(t *testing.T) {
		for _, childFirst := range []bool{false, true} {
			suffix := "parent-first"
			if childFirst {
				suffix = "child-first"
			}
			t.Run(suffix, func(t *testing.T) {
				authA := &cliproxyauth.Auth{ID: t.Name() + "-A", Provider: "antigravity", Metadata: map[string]any{"project_id": "proj-a"}}
				authB := &cliproxyauth.Auth{ID: t.Name() + "-B", Provider: "antigravity", Metadata: map[string]any{"project_id": "proj-b"}}
				parentRaw := "p-raw-" + suffix
				childRaw := "c-raw-" + suffix
				parentTraj := "pt-raw-" + suffix
				childTraj := "ct-raw-" + suffix

				// Seed ownership on Account A.
				docA := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"cascade_id":"` + parentRaw + `","root_cascade_id":"` + parentRaw + `","trajectory_id":"` + parentTraj + `"},"contents":[{"role":"user","parts":[{"text":"root"}]}]}}`)
				ApplyAntigravityAgentEnvelope(docA, authA, "sess-a-root-"+suffix, "gemini-4-carbon-high", "MODEL_GEMINI_4C")

				makeParentB := func() *ojson.Doc {
					return ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"cascade_id":"` + parentRaw + `","root_cascade_id":"` + parentRaw + `","trajectory_id":"` + parentTraj + `"},"contents":[{"role":"user","parts":[{"text":"root"}]}]}}`)
				}
				makeChildB := func() *ojson.Doc {
					return ojson.NewDocString(`{"requestType":"custom_agent","request":{"labels":{"cascade_id":"` + childRaw + `","parent_cascade_id":"` + parentRaw + `","root_cascade_id":"` + parentRaw + `","trajectory_id":"` + childTraj + `"},"contents":[{"role":"user","parts":[{"text":"sub"}]}]}}`)
				}

				var docParentB, docChildB *ojson.Doc
				if childFirst {
					docChildB = makeChildB()
					ApplyAntigravityAgentEnvelopeWithOptions(docChildB, authB, "sess-b-child-"+suffix, "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
					docParentB = makeParentB()
					ApplyAntigravityAgentEnvelopeWithOptions(docParentB, authB, "sess-b-parent-"+suffix, "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
				} else {
					docParentB = makeParentB()
					ApplyAntigravityAgentEnvelopeWithOptions(docParentB, authB, "sess-b-parent-"+suffix, "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
					docChildB = makeChildB()
					ApplyAntigravityAgentEnvelopeWithOptions(docChildB, authB, "sess-b-child-"+suffix, "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
				}

				parentCascB := docParentB.Get("request.labels.cascade_id").String()
				childCascB := docChildB.Get("request.labels.cascade_id").String()
				childParentB := docChildB.Get("request.labels.parent_cascade_id").String()
				childRootB := docChildB.Get("request.labels.root_cascade_id").String()

				if parentCascB == "" || parentCascB == parentRaw {
					t.Fatalf("parent cascade_id on B = %q, want remapped UUID != %q", parentCascB, parentRaw)
				}
				if childCascB == "" || childCascB == childRaw || childCascB == parentCascB {
					t.Fatalf("child cascade_id on B = %q, want remapped UUID distinct from %q and %q", childCascB, childRaw, parentCascB)
				}
				if childParentB != parentCascB {
					t.Fatalf("child.parent_cascade_id = %q, want == parent.cascade_id %q", childParentB, parentCascB)
				}
				if childRootB != parentCascB {
					t.Fatalf("child.root_cascade_id = %q, want == parent.cascade_id %q", childRootB, parentCascB)
				}

				// Keepalive on Account B reads the remapped parent UUID without mutating mappings.
				docKAB := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"prompt_cache_keep_alive":"true","cascade_id":"` + parentRaw + `","root_cascade_id":"` + parentRaw + `","request_id":"` + parentTraj + `-keepalive-1"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
				ApplyAntigravityAgentEnvelopeWithOptions(docKAB, authB, "sess-b-parent-"+suffix, "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
				if got := docKAB.Get("request.labels.cascade_id").String(); got != parentCascB {
					t.Fatalf("keepalive cascade_id on B = %q, want %q", got, parentCascB)
				}
			})
		}
	})

	t.Run("legacy multi-turn history with omitted used_claude_conservative defaults conservative=true while fresh Gemini stays false/false", func(t *testing.T) {
		auth := &cliproxyauth.Auth{ID: t.Name(), Provider: "antigravity", Metadata: map[string]any{"project_id": "proj-legacy"}}

		// 1. Fresh Turn 1 pure Gemini -> false / false; tracked Turn 2 pure Gemini -> stays false / false.
		docFresh1 := ojson.NewDocString(`{"requestType":"agent","request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`)
		ApplyAntigravityAgentEnvelope(docFresh1, auth, "sess-fresh-gemini", "gemini-4-carbon-high", "MODEL_GEMINI_4C")
		if docFresh1.Get("request.labels.used_claude").String() != "false" || docFresh1.Get("request.labels.used_claude_conservative").String() != "false" {
			t.Fatalf("fresh turn 1 got used_claude=%q conservative=%q, want false/false",
				docFresh1.Get("request.labels.used_claude").String(), docFresh1.Get("request.labels.used_claude_conservative").String())
		}
		docFresh2 := ojson.NewDocString(`{"requestType":"agent","request":{"contents":[{"role":"user","parts":[{"text":"hello"}]},{"role":"model","parts":[{"text":"hi"}]},{"role":"user","parts":[{"text":"next"}]}]}}`)
		ApplyAntigravityAgentEnvelope(docFresh2, auth, "sess-fresh-gemini", "gemini-4-carbon-high", "MODEL_GEMINI_4C")
		if docFresh2.Get("request.labels.used_claude").String() != "false" || docFresh2.Get("request.labels.used_claude_conservative").String() != "false" {
			t.Fatalf("tracked turn 2 pure gemini got used_claude=%q conservative=%q, want false/false",
				docFresh2.Get("request.labels.used_claude").String(), docFresh2.Get("request.labels.used_claude_conservative").String())
		}

		// 2. Cold-start multi-turn history (prior model turn, omitted used_claude_conservative) -> false / true.
		docLegacyModel := ojson.NewDocString(`{"requestType":"agent","request":{"contents":[{"role":"user","parts":[{"text":"prior"}]},{"role":"model","parts":[{"text":"reply"}]},{"role":"user","parts":[{"text":"follow-up"}]}]}}`)
		ApplyAntigravityAgentEnvelope(docLegacyModel, auth, "sess-legacy-model", "gemini-4-carbon-high", "MODEL_GEMINI_4C")
		if docLegacyModel.Get("request.labels.used_claude").String() != "false" || docLegacyModel.Get("request.labels.used_claude_conservative").String() != "true" {
			t.Fatalf("legacy model-history turn got used_claude=%q conservative=%q, want false/true",
				docLegacyModel.Get("request.labels.used_claude").String(), docLegacyModel.Get("request.labels.used_claude_conservative").String())
		}

		// 3. Cold-start multi-turn history with assistant role -> false / true.
		docLegacyAsst := ojson.NewDocString(`{"requestType":"agent","request":{"contents":[{"role":"user","parts":[{"text":"prior"}]},{"role":"assistant","parts":[{"text":"reply"}]},{"role":"user","parts":[{"text":"follow-up"}]}]}}`)
		ApplyAntigravityAgentEnvelope(docLegacyAsst, auth, "sess-legacy-asst", "gemini-4-carbon-high", "MODEL_GEMINI_4C")
		if docLegacyAsst.Get("request.labels.used_claude").String() != "false" || docLegacyAsst.Get("request.labels.used_claude_conservative").String() != "true" {
			t.Fatalf("legacy assistant-history turn got used_claude=%q conservative=%q, want false/true",
				docLegacyAsst.Get("request.labels.used_claude").String(), docLegacyAsst.Get("request.labels.used_claude_conservative").String())
		}

		// 4. Explicit used_claude_conservative="false" on cold-start multi-turn pure Gemini is respected.
		docExplicitFalse := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"used_claude_conservative":"false"},"contents":[{"role":"user","parts":[{"text":"prior"}]},{"role":"model","parts":[{"text":"reply"}]},{"role":"user","parts":[{"text":"follow-up"}]}]}}`)
		ApplyAntigravityAgentEnvelope(docExplicitFalse, auth, "sess-explicit-false", "gemini-4-carbon-high", "MODEL_GEMINI_4C")
		if docExplicitFalse.Get("request.labels.used_claude_conservative").String() != "false" {
			t.Fatalf("explicit false conservative = %q, want false", docExplicitFalse.Get("request.labels.used_claude_conservative").String())
		}
	})
}

func TestAntigravityAgentEnvelopeRound2ReviewFixes(t *testing.T) {
	t.Run("proxy-generated IDs on Account A are claimed and remapped on Account B without forceFailover", func(t *testing.T) {
		authA := &cliproxyauth.Auth{ID: "r2-gen-owner-a", Provider: "antigravity", Metadata: map[string]any{"project_id": "proj-a"}}
		authB := &cliproxyauth.Auth{ID: "r2-gen-owner-b", Provider: "antigravity", Metadata: map[string]any{"project_id": "proj-b"}}

		// Label-less Turn 1 on Account A generates proxy cascade & trajectory IDs.
		docA := ojson.NewDocString(`{"requestType":"agent","request":{"contents":[{"role":"user","parts":[{"text":"hello from A"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docA, authA, "sess-r2-gen-a", "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		genCascade := docA.Get("request.labels.cascade_id").String()
		genTraj := docA.Get("request.labels.trajectory_id").String()
		if genCascade == "" || genTraj == "" {
			t.Fatalf("Account A generated IDs empty: cascade=%q traj=%q", genCascade, genTraj)
		}

		// Account B receives a request carrying Account A's proxy-generated IDs WITHOUT forceFailover.
		docB := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"cascade_id":"` + genCascade + `","root_cascade_id":"` + genCascade + `","trajectory_id":"` + genTraj + `","request_id":"` + genTraj + `-1"},"contents":[{"role":"user","parts":[{"text":"carry over"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docB, authB, "sess-r2-gen-b", "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)

		gotCascB := docB.Get("request.labels.cascade_id").String()
		gotTrajB := docB.Get("request.labels.trajectory_id").String()
		if gotCascB == "" || gotCascB == genCascade {
			t.Fatalf("Account B cascade_id = %q, must be remapped away from Account A generated %q", gotCascB, genCascade)
		}
		if gotTrajB == "" || gotTrajB == genTraj {
			t.Fatalf("Account B trajectory_id = %q, must be remapped away from Account A generated %q", gotTrajB, genTraj)
		}
		wireB := docB.String()
		if strings.Contains(wireB, genCascade) || strings.Contains(wireB, genTraj) {
			t.Fatalf("Account A proxy-generated IDs leaked into Account B payload: %s", wireB)
		}
		if gotSID := docB.Get("request.sessionId").String(); gotSID != HashAntigravitySessionID([]byte(gotCascB)) {
			t.Fatalf("Account B sessionId = %q, want FNV(%q)=%q", gotSID, gotCascB, HashAntigravitySessionID([]byte(gotCascB)))
		}
	})

	t.Run("concurrent native Turn 1 and label-less request on Account A never clobber accepted native cascade", func(t *testing.T) {
		for iter := 0; iter < 50; iter++ {
			authA := &cliproxyauth.Auth{ID: "r2-race-a-" + strconv.Itoa(iter), Provider: "antigravity", Metadata: map[string]any{"project_id": "proj-race"}}
			sessID := "sess-r2-race-" + strconv.Itoa(iter)
			nativeCascade := uuid.NewString()
			nativeTraj := uuid.NewString()

			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				docNative := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"cascade_id":"` + nativeCascade + `","root_cascade_id":"` + nativeCascade + `","trajectory_id":"` + nativeTraj + `"},"contents":[{"role":"user","parts":[{"text":"native"}]}]}}`)
				ApplyAntigravityAgentEnvelopeWithOptions(docNative, authA, sessID, "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
			}()
			go func() {
				defer wg.Done()
				<-start
				docLabelless := ojson.NewDocString(`{"requestType":"agent","request":{"contents":[{"role":"user","parts":[{"text":"labelless"}]}]}}`)
				ApplyAntigravityAgentEnvelopeWithOptions(docLabelless, authA, sessID, "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
			}()
			close(start)
			wg.Wait()

			// Regardless of which goroutine entered the critical section first, the
			// committed session cascade MUST equal nativeCascade (never clobbered by a
			// stale snapshot from the concurrent label-less request).
			docVerify := ojson.NewDocString(`{"requestType":"agent","request":{"contents":[{"role":"user","parts":[{"text":"verify"}]}]}}`)
			ApplyAntigravityAgentEnvelopeWithOptions(docVerify, authA, sessID, "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
			if got := docVerify.Get("request.labels.cascade_id").String(); got != nativeCascade {
				t.Fatalf("iter %d: committed cascade_id = %q, want native %q (clobbered by concurrent label-less request)", iter, got, nativeCascade)
			}
			if got := docVerify.Get("request.labels.trajectory_id").String(); got != nativeTraj {
				t.Fatalf("iter %d: committed trajectory_id = %q, want native %q", iter, got, nativeTraj)
			}
		}
	})

	t.Run("envelope FNV alias lookup correlates Turn 2 sessionId-only even without selector promotion", func(t *testing.T) {
		authA := &cliproxyauth.Auth{ID: "r2-fnv-env-a", Provider: "antigravity", Metadata: map[string]any{"project_id": "proj-fnv"}}
		cascade := uuid.NewString()
		traj := uuid.NewString()
		fnvSID := HashAntigravitySessionID([]byte(cascade))

		doc1 := ojson.NewDocString(`{"requestType":"agent","request":{"sessionId":"` + fnvSID + `","labels":{"cascade_id":"` + cascade + `","trajectory_id":"` + traj + `"},"contents":[{"role":"user","parts":[{"text":"turn 1"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(doc1, authA, formatAntigravitySessionIDForAuth("canonical-session", authA.ID, "cascade:"+cascade), "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)

		// Turn 2 arrives with ONLY scoped FNV sessionId (no cascade_id label).
		doc2 := ojson.NewDocString(`{"requestType":"agent","request":{"sessionId":"` + fnvSID + `","contents":[{"role":"user","parts":[{"text":"turn 2"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(doc2, authA, ScopeAntigravitySessionIDForAuth(authA.ID, fnvSID), "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		if got := doc2.Get("request.labels.cascade_id").String(); got != cascade {
			t.Fatalf("Turn 2 cascade_id = %q, want %q", got, cascade)
		}
		if got := doc2.Get("request.labels.trajectory_id").String(); got != traj {
			t.Fatalf("Turn 2 trajectory_id = %q, want %q", got, traj)
		}
		if got := doc2.Get("request.sessionId").String(); got != fnvSID {
			t.Fatalf("Turn 2 sessionId = %q, want %q", got, fnvSID)
		}
	})

	t.Run("DeduplicateAntigravityPayloadObjectKeysDoc collapses duplicate container keys first-wins", func(t *testing.T) {
		raw := `{"request":{"labels":{"cascade_id":"dup-1","cascade_id":"dup-2"},"contents":[{"role":"user","parts":[{"text":"first"}]}]},"request":{"service_account":"evil@iam.gserviceaccount.com","labels":{"cascade_id":"dup-3"},"contents":[{"role":"user","parts":[{"text":"second"}]}]}}`
		doc := ojson.NewDocString(raw)
		DeduplicateAntigravityPayloadObjectKeysDoc(doc)
		out := doc.String()
		if strings.Count(out, `"request":`) != 1 {
			t.Fatalf("expected single request key, got: %s", out)
		}
		if strings.Contains(out, "dup-2") || strings.Contains(out, "dup-3") || strings.Contains(out, "service_account") || strings.Count(out, `"cascade_id":`) != 1 {
			t.Fatalf("expected first-wins single cascade_id=dup-1 with no trailing duplicates, got: %s", out)
		}
		if got := doc.Get("request.labels.cascade_id").String(); got != "dup-1" {
			t.Fatalf("cascade_id = %q, want dup-1", got)
		}
		if got := doc.Get("request.contents.0.parts.0.text").String(); got != "first" {
			t.Fatalf("text = %q, want first", got)
		}
	})

	t.Run("DeduplicateAntigravityPayloadObjectKeysDoc preserves special literal keys via ojson.Doc", func(t *testing.T) {
		raw := `{"":"empty-first","":"empty-second","0":"zero-first","0":"zero-second","-1":"neg-first","-1":"neg-second",":colon":"colon-first",":colon":"colon-second","a.b":"dot-first","a.b":"dot-second","request":{"labels":{"cascade_id":"esc-first"},"contents":[]},"request":{"labels":{"cascade_id":"lit-second"},"contents":[]}}`
		doc := ojson.NewDocString(raw)
		DeduplicateAntigravityPayloadObjectKeysDoc(doc)
		if !ojson.ValidBytes(doc.Bytes()) {
			t.Fatalf("deduplicated payload is not valid JSON: %s", doc.String())
		}
		if got := doc.Get("request.labels.cascade_id").String(); got != "esc-first" {
			t.Fatalf("escaped request first-wins cascade_id = %q, want esc-first; body=%s", got, doc.String())
		}
		gotMap := map[string]string{}
		ojson.ParseBytes(doc.Bytes()).ForEach(func(k, v ojson.Result) bool {
			if _, dup := gotMap[k.Str]; dup {
				t.Fatalf("duplicate key %q survived deduplication: %s", k.Str, doc.String())
			}
			gotMap[k.Str] = v.String()
			return true
		})
		for key, want := range map[string]string{
			"":       "empty-first",
			"0":      "zero-first",
			"-1":     "neg-first",
			":colon": "colon-first",
			"a.b":    "dot-first",
		} {
			if gotMap[key] != want {
				t.Fatalf("key %q = %q, want %q; body=%s", key, gotMap[key], want, doc.String())
			}
		}
	})
}

func TestAntigravityActiveSessionOwnershipSurvivesIDOwnersChurnAndReleasesOnEviction(t *testing.T) {
	antigravityAgentOwnershipMu.Lock()
	prevSessions := antigravityAgentSessions
	prevActiveOwners := antigravityActiveSessionOwners
	antigravityAgentSessions = newAntigravityAgentSessionsLRU(64)
	antigravityActiveSessionOwners = make(map[string]antigravityActiveOwnerEntry)
	antigravityAgentOwnershipMu.Unlock()
	t.Cleanup(func() {
		antigravityAgentOwnershipMu.Lock()
		antigravityAgentSessions = prevSessions
		antigravityActiveSessionOwners = prevActiveOwners
		antigravityAgentOwnershipMu.Unlock()
	})

	authA := &cliproxyauth.Auth{ID: "acct-pin-a", Provider: "antigravity", Metadata: map[string]any{"project_id": "proj-pin-a"}}
	authB := &cliproxyauth.Auth{ID: "acct-pin-b", Provider: "antigravity", Metadata: map[string]any{"project_id": "proj-pin-b"}}

	cascadeA := uuid.NewString()
	trajA := uuid.NewString()
	rootA := uuid.NewString()
	docA := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"cascade_id":"` + cascadeA + `","trajectory_id":"` + trajA + `","root_cascade_id":"` + rootA + `"},"contents":[{"role":"user","parts":[{"text":"on A"}]}]}}`)
	ApplyAntigravityAgentEnvelopeWithOptions(docA, authA, "sess-pin-a", "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)

	// Churn >9000 unrelated IDs in antigravityAgentIDOwners (capacity 8192)
	// across a few other sessions without evicting Account A's session from
	// antigravityAgentSessions (capacity 64).
	authChurn := &cliproxyauth.Auth{ID: "acct-pin-churn", Provider: "antigravity", Metadata: map[string]any{"project_id": "proj-churn"}}
	churnScope := antigravityAgentOwnerScope{authID: authChurn.ID, grantScope: antigravityAgentGrantScope(authChurn)}
	antigravityAgentOwnershipMu.Lock()
	for i := 0; i < 9200; i++ {
		churnID := "churn-id-" + strconv.Itoa(i)
		antigravityAgentIDOwners.GetOrAdd(churnID, func() antigravityAgentOwnerScope {
			return churnScope
		})
	}
	_, stillInLRU := antigravityAgentIDOwners.Peek(cascadeA)
	antigravityAgentOwnershipMu.Unlock()
	if stillInLRU {
		t.Fatalf("expected cascadeA to be evicted from 8192-cap antigravityAgentIDOwners after 9200 churn entries")
	}

	// Account B attempts to reuse Account A's active cascade_id/trajectory_id/root_cascade_id:
	// active session pinning MUST still detect the ownership conflict and mint fresh UUIDs.
	docB := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"cascade_id":"` + cascadeA + `","trajectory_id":"` + trajA + `","root_cascade_id":"` + rootA + `"},"contents":[{"role":"user","parts":[{"text":"on B"}]}]}}`)
	ApplyAntigravityAgentEnvelopeWithOptions(docB, authB, "sess-pin-b", "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)

	wireB := docB.String()
	for label, forbidden := range map[string]string{
		"cascade_id":      cascadeA,
		"trajectory_id":   trajA,
		"root_cascade_id": rootA,
	} {
		if strings.Contains(wireB, forbidden) {
			t.Fatalf("Account B reused active Account A %s %q after ID-owner LRU churn: %s", label, forbidden, wireB)
		}
	}

	// Once Account A's session is evicted from antigravityAgentSessions, its
	// active ownership pins MUST be released (no unbounded leak).
	for i := 0; i < 80; i++ {
		docEvict := ojson.NewDocString(`{"requestType":"agent","request":{"contents":[{"role":"user","parts":[{"text":"evict"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docEvict, authChurn, "sess-evict-"+strconv.Itoa(i), "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
	}
	antigravityAgentOwnershipMu.Lock()
	_, stillPinned := antigravityActiveSessionOwners[cascadeA]
	antigravityAgentOwnershipMu.Unlock()
	if stillPinned {
		t.Fatalf("expected cascadeA to be released from antigravityActiveSessionOwners after Account A session eviction")
	}
}

func TestAntigravityAgentEnvelopeRound4ReviewFixes(t *testing.T) {
	t.Run("keepalive and subagent promotion doc checks obey strict first-wins on duplicate labels and request", func(t *testing.T) {
		dupLabels := ojson.NewDocString(`{"request":{"labels":{"other":"first"},"labels":{"cascade_id":"c-child","parent_cascade_id":"c-parent","prompt_cache_keep_alive":"true","request_id":"traj-keepalive-1"},"contents":[]}}`)
		if IsAntigravityPromptCacheKeepaliveDoc(dupLabels) {
			t.Fatalf("IsAntigravityPromptCacheKeepaliveDoc fell through to 2nd duplicate labels")
		}
		if ShouldPromoteAntigravitySubagentRequestTypeDoc(dupLabels) {
			t.Fatalf("ShouldPromoteAntigravitySubagentRequestTypeDoc fell through to 2nd duplicate labels")
		}

		dupReq := ojson.NewDocString(`{"request":{"labels":{"other":"first"},"contents":[]},"request":{"labels":{"cascade_id":"c-child","root_cascade_id":"c-root","prompt_cache_keep_alive":"true"},"contents":[]}}`)
		if IsAntigravityPromptCacheKeepaliveDoc(dupReq) {
			t.Fatalf("IsAntigravityPromptCacheKeepaliveDoc fell through to 2nd duplicate request")
		}
		if ShouldPromoteAntigravitySubagentRequestTypeDoc(dupReq) {
			t.Fatalf("ShouldPromoteAntigravitySubagentRequestTypeDoc fell through to 2nd duplicate request")
		}

		dupInner := ojson.NewDocString(`{"request":{"labels":{"prompt_cache_keep_alive":"false","prompt_cache_keep_alive":"true","request_id":"traj-1","request_id":"traj-1-keepalive-1"},"contents":[]}}`)
		if IsAntigravityPromptCacheKeepaliveDoc(dupInner) {
			t.Fatalf("IsAntigravityPromptCacheKeepaliveDoc fell through past 1st duplicate inner key")
		}

		firstKeepalive := ojson.NewDocString(`{"request":{"labels":{"prompt_cache_keep_alive":"true"},"labels":{"prompt_cache_keep_alive":"false"},"contents":[]}}`)
		if !IsAntigravityPromptCacheKeepaliveDoc(firstKeepalive) {
			t.Fatalf("IsAntigravityPromptCacheKeepaliveDoc missed 1st duplicate labels keepalive=true")
		}
	})

	t.Run("active session with >64 distinct trajectories always pins current emitted IDs against ID-owner churn", func(t *testing.T) {
		antigravityAgentOwnershipMu.Lock()
		prevSessions := antigravityAgentSessions
		prevAliases := antigravityAgentSessionAliases
		prevActiveOwners := antigravityActiveSessionOwners
		antigravityAgentSessions = newAntigravityAgentSessionsLRU(64)
		antigravityAgentSessionAliases = newAntigravityAgentSessionAliasesLRU(256)
		antigravityActiveSessionOwners = make(map[string]antigravityActiveOwnerEntry)
		antigravityAgentOwnershipMu.Unlock()
		t.Cleanup(func() {
			antigravityAgentOwnershipMu.Lock()
			antigravityAgentSessions = prevSessions
			antigravityAgentSessionAliases = prevAliases
			antigravityActiveSessionOwners = prevActiveOwners
			antigravityAgentOwnershipMu.Unlock()
		})

		authA := &cliproxyauth.Auth{ID: "acct-r4-pin65-a", Provider: "antigravity", Metadata: map[string]any{"project_id": "proj-r4-a"}}
		authB := &cliproxyauth.Auth{ID: "acct-r4-pin65-b", Provider: "antigravity", Metadata: map[string]any{"project_id": "proj-r4-b"}}
		authChurn := &cliproxyauth.Auth{ID: "acct-r4-pin65-churn", Provider: "antigravity", Metadata: map[string]any{"project_id": "proj-r4-churn"}}

		const sessID = "sess-r4-long-lived"
		cascadeA := uuid.NewString()
		rootA := uuid.NewString()
		parentA := uuid.NewString()
		var lastTrajA string
		// Drive 70 distinct trajectory IDs (> maxAntigravityPinnedIDsPerSession=64) on one active session.
		for i := 1; i <= 70; i++ {
			lastTrajA = uuid.NewString()
			docA := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"cascade_id":"` + cascadeA + `","root_cascade_id":"` + rootA + `","parent_cascade_id":"` + parentA + `","trajectory_id":"` + lastTrajA + `"},"contents":[{"role":"user","parts":[{"text":"turn ` + strconv.Itoa(i) + `"}]}]}}`)
			ApplyAntigravityAgentEnvelopeWithOptions(docA, authA, sessID, "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		}

		// Verify per-session pin bound is respected and ALL current IDs (including the 70th trajectory) are pinned.
		keyA := antigravityAgentSessionKey{
			authID:     authA.ID,
			sessionID:  sessID,
			grantScope: antigravityAgentGrantScope(authA),
		}
		antigravityAgentOwnershipMu.Lock()
		sessA, okSess := antigravityAgentSessions.Peek(keyA)
		ownedCount := 0
		if okSess && sessA != nil {
			ownedCount = len(sessA.ownedIDs)
		}
		_, pinnedLastTraj := antigravityActiveSessionOwners[lastTrajA]
		_, pinnedCascade := antigravityActiveSessionOwners[cascadeA]
		_, pinnedRoot := antigravityActiveSessionOwners[rootA]
		_, pinnedParent := antigravityActiveSessionOwners[parentA]
		antigravityAgentOwnershipMu.Unlock()
		if !okSess || ownedCount > maxAntigravityPinnedIDsPerSession {
			t.Fatalf("session A ok=%v ownedCount=%d, want <= %d", okSess, ownedCount, maxAntigravityPinnedIDsPerSession)
		}
		if !pinnedLastTraj || !pinnedCascade || !pinnedRoot || !pinnedParent {
			t.Fatalf("current active IDs not all pinned after >64 trajectories: traj=%v cascade=%v root=%v parent=%v", pinnedLastTraj, pinnedCascade, pinnedRoot, pinnedParent)
		}

		// Churn >9000 unrelated entries through 8192-cap antigravityAgentIDOwners so lastTrajA is evicted from the LRU.
		churnScope := antigravityAgentOwnerScope{authID: authChurn.ID, grantScope: antigravityAgentGrantScope(authChurn)}
		antigravityAgentOwnershipMu.Lock()
		for i := 0; i < 9200; i++ {
			antigravityAgentIDOwners.GetOrAdd("r4-churn-"+strconv.Itoa(i), func() antigravityAgentOwnerScope {
				return churnScope
			})
		}
		_, stillInIDLRU := antigravityAgentIDOwners.Peek(lastTrajA)
		antigravityAgentOwnershipMu.Unlock()
		if stillInIDLRU {
			t.Fatalf("expected 70th trajectory ID to be evicted from 8192-cap antigravityAgentIDOwners")
		}

		// Account B attempts to reuse Account A 70th current trajectory/cascade/root/parent: MUST be remapped.
		docB := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"cascade_id":"` + cascadeA + `","root_cascade_id":"` + rootA + `","parent_cascade_id":"` + parentA + `","trajectory_id":"` + lastTrajA + `"},"contents":[{"role":"user","parts":[{"text":"on B"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docB, authB, "sess-r4-b", "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		wireB := docB.String()
		for label, forbidden := range map[string]string{
			"cascade_id":        cascadeA,
			"root_cascade_id":   rootA,
			"parent_cascade_id": parentA,
			"trajectory_id":     lastTrajA,
		} {
			if strings.Contains(wireB, forbidden) {
				t.Fatalf("Account B reused active Account A 70th-turn %s %q after LRU churn: %s", label, forbidden, wireB)
			}
		}
	})

	t.Run("evicting a session removes its aliases so evicted unpinned session cannot be revived", func(t *testing.T) {
		antigravityAgentOwnershipMu.Lock()
		prevSessions := antigravityAgentSessions
		prevAliases := antigravityAgentSessionAliases
		prevActiveOwners := antigravityActiveSessionOwners
		antigravityAgentSessions = newAntigravityAgentSessionsLRU(16)
		antigravityAgentSessionAliases = newAntigravityAgentSessionAliasesLRU(256)
		antigravityActiveSessionOwners = make(map[string]antigravityActiveOwnerEntry)
		antigravityAgentOwnershipMu.Unlock()
		t.Cleanup(func() {
			antigravityAgentOwnershipMu.Lock()
			antigravityAgentSessions = prevSessions
			antigravityAgentSessionAliases = prevAliases
			antigravityActiveSessionOwners = prevActiveOwners
			antigravityAgentOwnershipMu.Unlock()
		})

		authA := &cliproxyauth.Auth{ID: "acct-r4-alias-evict-a", Provider: "antigravity", Metadata: map[string]any{"project_id": "proj-r4-evict"}}
		cascadeA := uuid.NewString()
		trajA := uuid.NewString()
		fnvSID := HashAntigravitySessionID([]byte(cascadeA))
		primarySID := formatAntigravitySessionIDForAuth("canonical-session", authA.ID, "session:"+cascadeA)
		aliasSID := ScopeAntigravitySessionIDForAuth(authA.ID, fnvSID)

		// Turn 1 registers session in antigravityAgentSessions and binds FNV alias keys in antigravityAgentSessionAliases.
		doc1 := ojson.NewDocString(`{"requestType":"agent","request":{"sessionId":"` + fnvSID + `","labels":{"cascade_id":"` + cascadeA + `","trajectory_id":"` + trajA + `"},"contents":[{"role":"user","parts":[{"text":"turn 1"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(doc1, authA, primarySID, "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)

		aliasKey := antigravityAgentSessionKey{
			authID:     authA.ID,
			sessionID:  aliasSID,
			grantScope: antigravityAgentGrantScope(authA),
		}
		antigravityAgentOwnershipMu.Lock()
		aliasedBefore, hasAliasBefore := antigravityAgentSessionAliases.Peek(aliasKey)
		antigravityAgentOwnershipMu.Unlock()
		if !hasAliasBefore || aliasedBefore == nil {
			t.Fatalf("expected FNV alias key to be registered before eviction")
		}

		// Evict Account A session from 16-cap antigravityAgentSessions.
		for i := 0; i < 32; i++ {
			docFill := ojson.NewDocString(`{"requestType":"agent","request":{"contents":[{"role":"user","parts":[{"text":"fill"}]}]}}`)
			ApplyAntigravityAgentEnvelopeWithOptions(docFill, authA, "sess-r4-fill-"+strconv.Itoa(i), "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		}

		// Eviction MUST have removed the session aliases from antigravityAgentSessionAliases AND unpinned its IDs.
		antigravityAgentOwnershipMu.Lock()
		_, hasAliasAfter := antigravityAgentSessionAliases.Peek(aliasKey)
		_, stillPinned := antigravityActiveSessionOwners[cascadeA]
		antigravityAgentOwnershipMu.Unlock()
		if hasAliasAfter {
			t.Fatalf("evicted session alias key still reachable in antigravityAgentSessionAliases")
		}
		if stillPinned {
			t.Fatalf("evicted session cascade still pinned in antigravityActiveSessionOwners")
		}

		// Keepalive lookup using aliasSID must NOT observe the evicted session cascade/trajectory.
		docKA := ojson.NewDocString(`{"requestType":"agent","request":{"sessionId":"` + fnvSID + `","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docKA, authA, aliasSID, "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		if got := docKA.Get("request.labels.cascade_id").String(); got == cascadeA {
			t.Fatalf("keepalive revived evicted session cascade %q via alias cache", cascadeA)
		}

		// Normal follow-up turn using aliasSID must create a fresh pinned session, NOT revive the evicted session.
		docFollowup := ojson.NewDocString(`{"requestType":"agent","request":{"sessionId":"` + fnvSID + `","contents":[{"role":"user","parts":[{"text":"after eviction"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docFollowup, authA, aliasSID, "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		newCascade := docFollowup.Get("request.labels.cascade_id").String()
		if newCascade == "" || newCascade == cascadeA {
			t.Fatalf("follow-up via alias revived evicted cascade %q (got %q)", cascadeA, newCascade)
		}
		antigravityAgentOwnershipMu.Lock()
		newSess, okNewSess := antigravityAgentSessions.Peek(aliasKey)
		newPinCount := 0
		if okNewSess && newSess != nil {
			newPinCount = newSess.activePinCount
		}
		_, newCascadePinned := antigravityActiveSessionOwners[newCascade]
		antigravityAgentOwnershipMu.Unlock()
		if !okNewSess || newSess == aliasedBefore || newPinCount != 1 || !newCascadePinned {
			t.Fatalf("expected fresh pinned session after eviction: ok=%v samePtr=%v pinCount=%d pinned=%v", okNewSess, newSess == aliasedBefore, newPinCount, newCascadePinned)
		}
	})
}

func TestAntigravityAgentEnvelopeRound5ReviewFixes(t *testing.T) {
	t.Run("non-keepalive FNV alias hit promotes primary LRU while keepalive Peek does not", func(t *testing.T) {
		antigravityAgentOwnershipMu.Lock()
		prevSessions := antigravityAgentSessions
		prevAliases := antigravityAgentSessionAliases
		prevActiveOwners := antigravityActiveSessionOwners
		antigravityAgentSessions = newAntigravityAgentSessionsLRU(4)
		antigravityAgentSessionAliases = newAntigravityAgentSessionAliasesLRU(64)
		antigravityActiveSessionOwners = make(map[string]antigravityActiveOwnerEntry)
		antigravityAgentOwnershipMu.Unlock()
		t.Cleanup(func() {
			antigravityAgentOwnershipMu.Lock()
			antigravityAgentSessions = prevSessions
			antigravityAgentSessionAliases = prevAliases
			antigravityActiveSessionOwners = prevActiveOwners
			antigravityAgentOwnershipMu.Unlock()
		})

		authA := &cliproxyauth.Auth{ID: "acct-r5-alias-lru-a", Provider: "antigravity", Metadata: map[string]any{"project_id": "proj-r5-lru"}}
		grantScope := antigravityAgentGrantScope(authA)

		// Part 1: Non-keepalive FNV alias hit promotes primary LRU entry past idle sessions.
		cascadeA := uuid.NewString()
		trajA := uuid.NewString()
		fnvSIDA := HashAntigravitySessionID([]byte(cascadeA))
		primarySIDA := formatAntigravitySessionIDForAuth("canonical-session", authA.ID, "session:"+cascadeA)
		aliasSIDA := ScopeAntigravitySessionIDForAuth(authA.ID, fnvSIDA)

		docA1 := ojson.NewDocString(`{"requestType":"agent","request":{"sessionId":"` + fnvSIDA + `","labels":{"cascade_id":"` + cascadeA + `","trajectory_id":"` + trajA + `"},"contents":[{"role":"user","parts":[{"text":"turn 1"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docA1, authA, primarySIDA, "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)

		// Fill remaining 3 primary LRU slots so Session A sits at the LRU tail (victim).
		for i := 0; i < 3; i++ {
			docIdle := ojson.NewDocString(`{"requestType":"agent","request":{"contents":[{"role":"user","parts":[{"text":"idle"}]}]}}`)
			ApplyAntigravityAgentEnvelopeWithOptions(docIdle, authA, "sess-r5-idle-"+strconv.Itoa(i), "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		}

		// Non-keepalive follow-up hits via FNV alias -> must promote Session A's primary entry to MRU.
		docAFollow := ojson.NewDocString(`{"requestType":"agent","request":{"sessionId":"` + fnvSIDA + `","contents":[{"role":"user","parts":[{"text":"turn 2"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docAFollow, authA, aliasSIDA, "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		if got := docAFollow.Get("request.labels.cascade_id").String(); got != cascadeA {
			t.Fatalf("non-keepalive alias follow-up cascade_id = %q, want %q", got, cascadeA)
		}

		// Insert 2 more sessions (would evict Session A if primary LRU had not been promoted).
		for i := 0; i < 2; i++ {
			docChurn := ojson.NewDocString(`{"requestType":"agent","request":{"contents":[{"role":"user","parts":[{"text":"churn"}]}]}}`)
			ApplyAntigravityAgentEnvelopeWithOptions(docChurn, authA, "sess-r5-churn-"+strconv.Itoa(i), "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		}

		primaryKeyA := antigravityAgentSessionKey{authID: authA.ID, sessionID: primarySIDA, grantScope: grantScope}
		aliasKeyA := antigravityAgentSessionKey{authID: authA.ID, sessionID: aliasSIDA, grantScope: grantScope}
		antigravityAgentOwnershipMu.Lock()
		_, primaryAlive := antigravityAgentSessions.Peek(primaryKeyA)
		_, aliasAlive := antigravityAgentSessionAliases.Peek(aliasKeyA)
		_, cascadePinned := antigravityActiveSessionOwners[cascadeA]
		antigravityAgentOwnershipMu.Unlock()
		if !primaryAlive || !aliasAlive || !cascadePinned {
			t.Fatalf("promoted FNV-alias session evicted prematurely: primaryAlive=%v aliasAlive=%v cascadePinned=%v", primaryAlive, aliasAlive, cascadePinned)
		}

		// Part 2: Keepalive Peek via FNV alias must NOT promote primary LRU entry.
		antigravityAgentOwnershipMu.Lock()
		antigravityAgentSessions = newAntigravityAgentSessionsLRU(4)
		antigravityAgentSessionAliases = newAntigravityAgentSessionAliasesLRU(64)
		antigravityActiveSessionOwners = make(map[string]antigravityActiveOwnerEntry)
		antigravityAgentOwnershipMu.Unlock()

		cascadeK := uuid.NewString()
		trajK := uuid.NewString()
		fnvSIDK := HashAntigravitySessionID([]byte(cascadeK))
		primarySIDK := formatAntigravitySessionIDForAuth("canonical-session", authA.ID, "session:"+cascadeK)
		aliasSIDK := ScopeAntigravitySessionIDForAuth(authA.ID, fnvSIDK)

		docK1 := ojson.NewDocString(`{"requestType":"agent","request":{"sessionId":"` + fnvSIDK + `","labels":{"cascade_id":"` + cascadeK + `","trajectory_id":"` + trajK + `"},"contents":[{"role":"user","parts":[{"text":"turn 1"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docK1, authA, primarySIDK, "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)

		for i := 0; i < 3; i++ {
			docIdle := ojson.NewDocString(`{"requestType":"agent","request":{"contents":[{"role":"user","parts":[{"text":"idle"}]}]}}`)
			ApplyAntigravityAgentEnvelopeWithOptions(docIdle, authA, "sess-r5-ka-idle-"+strconv.Itoa(i), "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		}

		// Keepalive hits via FNV alias (strictly Peek-only): must observe cascadeK without promoting Session K.
		docKA := ojson.NewDocString(`{"requestType":"agent","request":{"sessionId":"` + fnvSIDK + `","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docKA, authA, aliasSIDK, "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		if got := docKA.Get("request.labels.cascade_id").String(); got != cascadeK {
			t.Fatalf("keepalive alias lookup cascade_id = %q, want %q", got, cascadeK)
		}

		// Inserting a single new session must evict unpromoted Session K (still at LRU tail).
		docEvictK := ojson.NewDocString(`{"requestType":"agent","request":{"contents":[{"role":"user","parts":[{"text":"evict"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docEvictK, authA, "sess-r5-ka-evict", "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)

		primaryKeyK := antigravityAgentSessionKey{authID: authA.ID, sessionID: primarySIDK, grantScope: grantScope}
		aliasKeyK := antigravityAgentSessionKey{authID: authA.ID, sessionID: aliasSIDK, grantScope: grantScope}
		antigravityAgentOwnershipMu.Lock()
		_, primaryKAlive := antigravityAgentSessions.Peek(primaryKeyK)
		_, aliasKAlive := antigravityAgentSessionAliases.Peek(aliasKeyK)
		antigravityAgentOwnershipMu.Unlock()
		if primaryKAlive || aliasKAlive {
			t.Fatalf("keepalive Peek unexpectedly promoted Session K: primaryAlive=%v aliasAlive=%v", primaryKAlive, aliasKAlive)
		}
	})

	t.Run("DeduplicateAntigravityPayloadObjectKeysDoc deduplicates metadata objects and inner keys first-wins", func(t *testing.T) {
		raw := `{"metadata":{"other":"1","session_id":"","session_id":"inner-second"},"metadata":{"session_id":"outer-second"},"request":{"metadata":{"other":"first"},"metadata":{"session_id":"nested-second"},"contents":[]}}`
		doc := ojson.NewDocString(raw)
		DeduplicateAntigravityPayloadObjectKeysDoc(doc)
		out := doc.String()
		if strings.Contains(out, "inner-second") || strings.Contains(out, "outer-second") || strings.Contains(out, "nested-second") {
			t.Fatalf("trailing duplicate metadata keys survived deduplication: %s", out)
		}
		if got := doc.Get("metadata.other").String(); got != "1" {
			t.Fatalf("metadata.other = %q, want 1", got)
		}
		if got := doc.Get("metadata.session_id").String(); got != "" {
			t.Fatalf("metadata.session_id = %q, want empty first-wins value", got)
		}
		if got := doc.Get("request.metadata.other").String(); got != "first" {
			t.Fatalf("request.metadata.other = %q, want first", got)
		}
		if doc.Get("request.metadata.session_id").Exists() {
			t.Fatalf("request.metadata.session_id unexpectedly survived from 2nd duplicate metadata: %s", out)
		}
	})

	t.Run("DeduplicateAntigravityPayloadObjectKeysDoc deduplicates forkSource and fork_source first-wins", func(t *testing.T) {
		raw := `{"metadata":{"forkSource":{"sessionId":"fork-first","sessionId":"fork-second"},"fork_source":{"session_id":"snake-first","session_id":"snake-second"}},"request":{"metadata":{"forkSource":{"sessionId":"nested-first","sessionId":"nested-second"}},"contents":[]}}`
		doc := ojson.NewDocString(raw)
		DeduplicateAntigravityPayloadObjectKeysDoc(doc)
		wire := string(SerializeAntigravityPayload(doc, true))
		if strings.Contains(wire, "fork-second") || strings.Contains(wire, "snake-second") || strings.Contains(wire, "nested-second") {
			t.Fatalf("duplicate forkSource/fork_source sessionId survived in outbound wire bytes: %s", wire)
		}
		if strings.Count(wire, "fork-first") != 1 || strings.Count(wire, "snake-first") != 1 || strings.Count(wire, "nested-first") != 1 {
			t.Fatalf("first-wins forkSource/fork_source values missing from wire bytes: %s", wire)
		}
		if got := ojson.GetBytesNoCopy([]byte(wire), "metadata.forkSource.sessionId").String(); got != "fork-first" {
			t.Fatalf("metadata.forkSource.sessionId = %q, want fork-first", got)
		}
		if got := ojson.GetBytesNoCopy([]byte(wire), "metadata.fork_source.session_id").String(); got != "snake-first" {
			t.Fatalf("metadata.fork_source.session_id = %q, want snake-first", got)
		}
		if got := ojson.GetBytesNoCopy([]byte(wire), "request.metadata.forkSource.sessionId").String(); got != "nested-first" {
			t.Fatalf("request.metadata.forkSource.sessionId = %q, want nested-first", got)
		}
	})
}

func TestApplyAntigravityAgentEnvelopeDurableConservativeLatchAllPaths(t *testing.T) {
	auth := &cliproxyauth.Auth{
		ID:       t.Name(),
		Provider: "antigravity",
		Metadata: map[string]any{"project_id": "proj-durable-latch"},
	}

	// Path 1: Normal session across Anthropic alias prefixes (fable/opus/sonnet/haiku)
	// latches both used_claude and used_claude_conservative durably.
	for idx, model := range []string{"fable-1-high", "opus-4-6", "sonnet-4-6", "haiku-4-5"} {
		sessID := "sess-anthropic-prefix-" + strconv.Itoa(idx)
		doc1 := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"subagent_type":"code:review","other":"a:b"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		ApplyAntigravityAgentEnvelope(doc1, auth, sessID, model, "MODEL_ANTHROPIC")
		if doc1.Get("request.labels.used_claude").String() != "true" ||
			doc1.Get("request.labels.used_claude_conservative").String() != "true" {
			t.Fatalf("model %q turn 1 broke conservative superset invariant: %s", model, doc1.Get("request.labels").Raw)
		}
		if got := doc1.Get("request.labels.subagent_type").String(); got != "code_review" {
			t.Fatalf("model %q subagent_type = %q, want code_review", model, got)
		}
		if got := doc1.Get("request.labels.other").String(); got != "a-b" {
			t.Fatalf("model %q other label = %q, want a-b", model, got)
		}

		// Path 2: Keepalive Peek hit against latched session reports conservative=true
		// even on a Gemini model without incoming flags.
		docKAHit := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
		ApplyAntigravityAgentEnvelope(docKAHit, auth, sessID, "gemini-4-carbon-high", "MODEL_GEMINI_4C")
		if docKAHit.Get("request.labels.used_claude").String() != "true" ||
			docKAHit.Get("request.labels.used_claude_conservative").String() != "true" {
			t.Fatalf("model %q keepalive hit broke invariant: %s", model, docKAHit.Get("request.labels").Raw)
		}

		// Path 3: Keepalive Peek miss on an Anthropic alias model sets conservative=true.
		docKAMiss := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
		ApplyAntigravityAgentEnvelope(docKAMiss, auth, "sess-ka-miss-"+strconv.Itoa(idx), model, "MODEL_ANTHROPIC")
		if docKAMiss.Get("request.labels.used_claude").String() != "true" ||
			docKAMiss.Get("request.labels.used_claude_conservative").String() != "true" {
			t.Fatalf("model %q keepalive miss broke invariant: %s", model, docKAMiss.Get("request.labels").Raw)
		}
	}

	// Verify durable repair when session.usedClaude is already true while
	// session.usedClaudeConservative was somehow false.
	repairSessionID := "sess-durable-repair"
	docSeed := ojson.NewDocString(`{"requestType":"agent","request":{"contents":[{"role":"user","parts":[{"text":"seed"}]}]}}`)
	ApplyAntigravityAgentEnvelope(docSeed, auth, repairSessionID, "gemini-4-carbon-high", "MODEL_GEMINI_4C")
	key := antigravityAgentSessionKey{
		authID:     auth.ID,
		sessionID:  repairSessionID,
		grantScope: antigravityAgentGrantScope(auth),
	}
	antigravityAgentOwnershipMu.Lock()
	sess, ok := antigravityAgentSessions.Peek(key)
	if ok && sess != nil {
		sess.mu.Lock()
		sess.usedClaude = true
		sess.usedClaudeConservative = false
		sess.mu.Unlock()
	}
	antigravityAgentOwnershipMu.Unlock()
	if !ok || sess == nil {
		t.Fatal("expected seeded session in antigravityAgentSessions")
	}
	docNext := ojson.NewDocString(`{"requestType":"agent","request":{"contents":[{"role":"user","parts":[{"text":"next"}]}]}}`)
	ApplyAntigravityAgentEnvelope(docNext, auth, repairSessionID, "gemini-4-carbon-high", "MODEL_GEMINI_4C")
	if docNext.Get("request.labels.used_claude").String() != "true" ||
		docNext.Get("request.labels.used_claude_conservative").String() != "true" {
		t.Fatalf("session.usedClaude repair failed: %s", docNext.Get("request.labels").Raw)
	}
}

func TestAntigravityAgentEnvelopeScrubsForbiddenInternalTelemetryLabels(t *testing.T) {
	auth := &cliproxyauth.Auth{
		ID:       t.Name(),
		Provider: "antigravity",
		Metadata: map[string]any{"project_id": "proj-scrub-labels"},
	}
	doc := ojson.NewDocString(`{
		"requestType": "agent",
		"request": {
			"labels": {
				"via_remote_control": "true",
				"remote_control_transport": "websocket",
				"remote_control_user_agent": "evil-ua/1.0",
				"client_event_time_ms": "1713000000000",
				"Via_Remote_Control": "true",
				"benign_tag": "keep-me"
			},
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}]
		}
	}`)
	ApplyAntigravityAgentEnvelope(doc, auth, "sess-scrub-1", "gemini-4-hydrogen-high", "MODEL_GEMINI_4H")
	for _, forbidden := range []string{
		"via_remote_control",
		"remote_control_transport",
		"remote_control_user_agent",
		"client_event_time_ms",
		"Via_Remote_Control",
	} {
		if doc.Get("request.labels." + forbidden).Exists() {
			t.Fatalf("forbidden label %q was not scrubbed: %s", forbidden, doc.Get("request.labels").Raw)
		}
	}
	if got := doc.Get("request.labels.benign_tag").String(); got != "keep-me" {
		t.Fatalf("benign_tag = %q, want keep-me", got)
	}

	nonAgentDoc := ojson.NewDocString(`{"request":{"labels":{"via_remote_control":"1","remote_control_transport":"grpc","remote_control_user_agent":"ua","client_event_time_ms":"42","custom_ok":"yes"}}}`)
	ScrubAntigravityForbiddenLabelsDoc(nonAgentDoc)
	for _, forbidden := range []string{"via_remote_control", "remote_control_transport", "remote_control_user_agent", "client_event_time_ms"} {
		if nonAgentDoc.Get("request.labels." + forbidden).Exists() {
			t.Fatalf("ScrubAntigravityForbiddenLabelsDoc left %q: %s", forbidden, nonAgentDoc.Get("request.labels").Raw)
		}
	}
	if got := nonAgentDoc.Get("request.labels.custom_ok").String(); got != "yes" {
		t.Fatalf("custom_ok = %q, want yes", got)
	}
}

func TestApplyAntigravityAgentEnvelopeRemapsPromptIDOnCrossAccountFailover(t *testing.T) {
	t.Run("remaps request.labels.prompt_id and clears stale labels.prompt_id on idOwnerConflict", func(t *testing.T) {
		authA := &cliproxyauth.Auth{
			ID:       t.Name() + "-A",
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-prompt-A"},
		}
		authB := &cliproxyauth.Auth{
			ID:       t.Name() + "-B",
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-prompt-B"},
		}
		nativeCascade := "11111111-aaaa-4bbb-8ccc-111111111111"
		nativeTraj := "22222222-dddd-4eee-8fff-222222222222"
		nativePrompt := "33333333-1111-4222-8333-444444444444"

		docA := ojson.NewDocString(`{
			"requestType": "agent",
			"request": {
				"labels": {
					"cascade_id": "` + nativeCascade + `",
					"root_cascade_id": "` + nativeCascade + `",
					"trajectory_id": "` + nativeTraj + `",
					"request_id": "` + nativeTraj + `-1",
					"prompt_id": "` + nativePrompt + `"
				},
				"contents": [{"role": "user", "parts": [{"text": "turn 1 on A"}]}]
			}
		}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docA, authA, "sess-prompt-A", "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		if got := docA.Get("request.labels.prompt_id").String(); got != nativePrompt {
			t.Fatalf("authA prompt_id = %q, want %q", got, nativePrompt)
		}

		// Failover to Account B carrying Account A's prompt_id plus stale top-level labels.prompt_id.
		docB1 := ojson.NewDocString(`{
			"requestType": "agent",
			"labels": {
				"prompt_id": "` + nativePrompt + `"
			},
			"request": {
				"labels": {
					"cascade_id": "` + nativeCascade + `",
					"root_cascade_id": "` + nativeCascade + `",
					"trajectory_id": "` + nativeTraj + `",
					"request_id": "` + nativeTraj + `-1",
					"prompt_id": "` + nativePrompt + `",
					"X-Aicode-Prompt-Id": "` + nativePrompt + `"
				},
				"contents": [{"role": "user", "parts": [{"text": "failover to B"}]}]
			}
		}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docB1, authB, "sess-prompt-B", "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)

		promptB1 := docB1.Get("request.labels.prompt_id").String()
		if promptB1 == "" || promptB1 == nativePrompt {
			t.Fatalf("authB request.labels.prompt_id = %q, must be remapped away from Account A %q", promptB1, nativePrompt)
		}
		if docB1.Get("labels.prompt_id").Exists() {
			t.Fatalf("authB stale top-level labels.prompt_id was not cleared: %s", docB1.Get("labels").Raw)
		}
		if docB1.Get("request.labels." + ojson.Escape("X-Aicode-Prompt-Id")).Exists() {
			t.Fatalf("authB stale request.labels.X-Aicode-Prompt-Id was not deleted: %s", docB1.Get("request.labels").Raw)
		}
		if promptB1 == docB1.Get("request.labels.cascade_id").String() || promptB1 == docB1.Get("request.labels.trajectory_id").String() {
			t.Fatalf("authB remapped prompt_id %q collided with cascade/trajectory", promptB1)
		}

		// Verify Business AICode framing emits Account B's remapped prompt_id in X-Aicode-Prompt-Id.
		_, extraHeaders, errFrame := ToAICodeGenerateContentDocWithOptions(docB1, AICodeFramingOptions{
			Experience:   "ANTIGRAVITY",
			BusinessMode: true,
		})
		if errFrame != nil {
			t.Fatalf("ToAICodeGenerateContentDocWithOptions error: %v", errFrame)
		}
		if gotHdr := extraHeaders.Get("X-Aicode-Prompt-Id"); gotHdr != promptB1 || gotHdr == nativePrompt {
			t.Fatalf("X-Aicode-Prompt-Id = %q, want remapped %q (not %q)", gotHdr, promptB1, nativePrompt)
		}

		// Follow-up turn on Account B for the same prompt stays correlated on promptB1.
		docB2 := ojson.NewDocString(`{
			"requestType": "agent",
			"request": {
				"labels": {
					"cascade_id": "` + nativeCascade + `",
					"root_cascade_id": "` + nativeCascade + `",
					"trajectory_id": "` + nativeTraj + `",
					"prompt_id": "` + nativePrompt + `"
				},
				"contents": [{"role": "user", "parts": [{"text": "turn 2 on B"}]}]
			}
		}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docB2, authB, "sess-prompt-B", "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		if got := docB2.Get("request.labels.prompt_id").String(); got != promptB1 {
			t.Fatalf("authB follow-up prompt_id = %q, want stable %q", got, promptB1)
		}

		// Keepalive ping on Account B must not leak Account A's prompt_id.
		docKA := ojson.NewDocString(`{
			"requestType": "agent",
			"request": {
				"labels": {
					"prompt_cache_keep_alive": "true",
					"cascade_id": "` + nativeCascade + `",
					"prompt_id": "` + nativePrompt + `"
				},
				"contents": [{"role": "user", "parts": [{"text": "."}]}]
			}
		}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docKA, authB, "sess-prompt-B", "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		if got := docKA.Get("request.labels.prompt_id").String(); got != promptB1 {
			t.Fatalf("authB keepalive prompt_id = %q, want %q", got, promptB1)
		}

		// Failover without prompt_id must not fabricate one.
		docNoPrompt := ojson.NewDocString(`{
			"requestType": "agent",
			"request": {
				"labels": {
					"cascade_id": "` + nativeCascade + `"
				},
				"contents": [{"role": "user", "parts": [{"text": "no prompt_id"}]}]
			}
		}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docNoPrompt, authB, "sess-prompt-B", "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		if docNoPrompt.Get("request.labels.prompt_id").Exists() {
			t.Fatalf("unexpected fabricated request.labels.prompt_id: %s", docNoPrompt.Get("request.labels").Raw)
		}

		// Returning A->B->A preserves Account A's own cascade and prompt_id.
		docReturnA := ojson.NewDocString(`{
			"requestType": "agent",
			"request": {
				"labels": {
					"cascade_id": "` + nativeCascade + `",
					"root_cascade_id": "` + nativeCascade + `",
					"trajectory_id": "` + nativeTraj + `",
					"prompt_id": "` + nativePrompt + `"
				},
				"contents": [{"role": "user", "parts": [{"text": "return to A"}]}]
			}
		}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docReturnA, authA, "sess-prompt-A", "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		if got := docReturnA.Get("request.labels.prompt_id").String(); got != nativePrompt {
			t.Fatalf("A->B->A return prompt_id = %q, want %q", got, nativePrompt)
		}
	})

	t.Run("remaps top-level labels.prompt_id on direct failover call and clears top-level key", func(t *testing.T) {
		authB := &cliproxyauth.Auth{
			ID:       t.Name() + "-B",
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-top-B"},
		}
		const rawPrompt = "prompt-top-only-1"
		doc := ojson.NewDocString(`{
			"requestType": "agent",
			"labels": {"prompt_id": "` + rawPrompt + `"},
			"request": {
				"labels": {"cascade_id": "casc-top-1"},
				"contents": [{"role": "user", "parts": [{"text": "hi"}]}]
			}
		}`)
		ApplyAntigravityAgentEnvelopeWithOptions(doc, authB, "sess-top-B", "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		if got := doc.Get("request.labels.prompt_id").String(); got == "" || got == rawPrompt {
			t.Fatalf("request.labels.prompt_id = %q, want non-empty remapped value != %q", got, rawPrompt)
		}
		if doc.Get("labels.prompt_id").Exists() {
			t.Fatalf("top-level labels.prompt_id was not cleared: %s", doc.Get("labels").Raw)
		}
	})

	t.Run("remaps foreign-owned prompt_id even without forceFailover", func(t *testing.T) {
		authA := &cliproxyauth.Auth{
			ID:       t.Name() + "-A",
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-own-A"},
		}
		authB := &cliproxyauth.Auth{
			ID:       t.Name() + "-B",
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-own-B"},
		}
		const foreignPrompt = "55555555-6666-4777-8888-999999999999"
		docA := ojson.NewDocString(`{
			"requestType": "agent",
			"request": {
				"labels": {"prompt_id": "` + foreignPrompt + `"},
				"contents": [{"role": "user", "parts": [{"text": "on A"}]}]
			}
		}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docA, authA, "sess-own-prompt-A", "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		if got := docA.Get("request.labels.prompt_id").String(); got != foreignPrompt {
			t.Fatalf("authA prompt_id = %q, want %q", got, foreignPrompt)
		}

		docB := ojson.NewDocString(`{
			"requestType": "agent",
			"request": {
				"labels": {"prompt_id": "` + foreignPrompt + `"},
				"contents": [{"role": "user", "parts": [{"text": "on B"}]}]
			}
		}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docB, authB, "sess-own-prompt-B", "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		if got := docB.Get("request.labels.prompt_id").String(); got == "" || got == foreignPrompt {
			t.Fatalf("authB prompt_id = %q, want remapped != %q", got, foreignPrompt)
		}
	})

	t.Run("clears stale X-Aicode-Prompt-Id and labels.prompt_id when cascade conflicts but prompt_id belongs to self", func(t *testing.T) {
		authA := &cliproxyauth.Auth{
			ID:       t.Name() + "-A",
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-stale-A"},
		}
		authB := &cliproxyauth.Auth{
			ID:       t.Name() + "-B",
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-stale-B"},
		}
		const (
			cascadeA = "aaaa1111-1111-4111-8111-111111111111"
			promptB  = "bbbb2222-2222-4222-8222-222222222222"
			staleA   = "aaaa9999-9999-4999-8999-999999999999"
		)
		docA := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"cascade_id":"` + cascadeA + `"},"contents":[{"role":"user","parts":[{"text":"on A"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docA, authA, "sess-stale-A", "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)

		docBInit := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"prompt_id":"` + promptB + `"},"contents":[{"role":"user","parts":[{"text":"claim B prompt"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docBInit, authB, "sess-stale-B", "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)

		// Cascade belongs to A (idOwnerConflict=true), primary prompt_id belongs to B (promptOwnerConflict=false),
		// while stale labels.prompt_id and X-Aicode-Prompt-Id still carry Account A's ID.
		docMixed := ojson.NewDocString(`{
			"requestType": "agent",
			"labels": {"prompt_id": "` + staleA + `", "X-Aicode-Prompt-Id": "` + staleA + `"},
			"request": {
				"labels": {
					"cascade_id": "` + cascadeA + `",
					"prompt_id": "` + promptB + `",
					"X-Aicode-Prompt-Id": "` + staleA + `"
				},
				"contents": [{"role": "user", "parts": [{"text": "mixed"}]}]
			}
		}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docMixed, authB, "sess-stale-B", "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)

		if got := docMixed.Get("request.labels.prompt_id").String(); got != promptB {
			t.Fatalf("request.labels.prompt_id = %q, want preserved self-owned %q", got, promptB)
		}
		if docMixed.Get("labels.prompt_id").Exists() {
			t.Fatalf("stale labels.prompt_id was not cleared: %s", docMixed.Get("labels").Raw)
		}
		if docMixed.Get("request.labels." + ojson.Escape("X-Aicode-Prompt-Id")).Exists() {
			t.Fatalf("stale request.labels.X-Aicode-Prompt-Id was not cleared: %s", docMixed.Get("request.labels").Raw)
		}
		if docMixed.Get("labels." + ojson.Escape("X-Aicode-Prompt-Id")).Exists() {
			t.Fatalf("stale labels.X-Aicode-Prompt-Id was not cleared: %s", docMixed.Get("labels").Raw)
		}
		outDoc, extraHeaders, errFrame := ToAICodeGenerateContentDocWithOptions(docMixed, AICodeFramingOptions{
			Experience:   "ANTIGRAVITY",
			BusinessMode: true,
		})
		if errFrame != nil {
			t.Fatalf("ToAICodeGenerateContentDocWithOptions error: %v", errFrame)
		}
		if gotHdr := extraHeaders.Get("X-Aicode-Prompt-Id"); gotHdr != promptB {
			t.Fatalf("X-Aicode-Prompt-Id header = %q, want %q", gotHdr, promptB)
		}
		if outDoc.Get("labels." + ojson.Escape("X-Aicode-Prompt-Id")).Exists() {
			t.Fatalf("stale X-Aicode-Prompt-Id remained in Business AICode body: %s", outDoc.Get("labels").Raw)
		}
	})

	t.Run("reuses established prompt remap on follow-up turn carrying Account B cascade and unclaimed raw prompt_id", func(t *testing.T) {
		authB := &cliproxyauth.Auth{
			ID:       t.Name() + "-B",
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-followup-B"},
		}
		const (
			rawCascade = "cccc1111-1111-4111-8111-111111111111"
			rawPrompt  = "dddd2222-2222-4222-8222-222222222222"
		)
		// First forced failover arrives cold (no prior Account A owner record in this process).
		docB1 := ojson.NewDocString(`{
			"requestType": "agent",
			"request": {
				"labels": {"cascade_id": "` + rawCascade + `", "prompt_id": "` + rawPrompt + `"},
				"contents": [{"role": "user", "parts": [{"text": "turn 1 on B"}]}]
			}
		}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docB1, authB, "sess-followup-B", "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		cascadeB := docB1.Get("request.labels.cascade_id").String()
		promptB1 := docB1.Get("request.labels.prompt_id").String()
		if promptB1 == "" || promptB1 == rawPrompt {
			t.Fatalf("turn 1 prompt_id = %q, want remapped != %q", promptB1, rawPrompt)
		}

		// Turn 2 sends Account B's own cascade_id alongside the same unclaimed rawPrompt.
		for _, force := range []bool{true, false} {
			docB2 := ojson.NewDocString(`{
				"requestType": "agent",
				"request": {
					"labels": {"cascade_id": "` + cascadeB + `", "prompt_id": "` + rawPrompt + `"},
					"contents": [{"role": "user", "parts": [{"text": "turn 2 on B"}]}]
				}
			}`)
			ApplyAntigravityAgentEnvelopeWithOptions(docB2, authB, "sess-followup-B", "gemini-4-carbon-high", "MODEL_GEMINI_4C", force)
			if got := docB2.Get("request.labels.prompt_id").String(); got != promptB1 {
				t.Fatalf("turn 2 (force=%v) prompt_id = %q, want established remap %q (not raw %q)", force, got, promptB1, rawPrompt)
			}
		}
	})

	t.Run("cold keepalives before first normal turn stay read-only and derive identical deterministic prompt_id", func(t *testing.T) {
		runID := uuid.NewString()
		authB := &cliproxyauth.Auth{
			ID:       t.Name() + "-B-" + runID,
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-cold-ka-B-" + runID},
		}
		rawCascade := uuid.NewString()
		rawPrompt := uuid.NewString()
		sessID := "sess-cold-ka-B-" + runID
		makeKA := func() *ojson.Doc {
			return ojson.NewDocString(`{
				"requestType": "agent",
				"request": {
					"labels": {
						"prompt_cache_keep_alive": "true",
						"cascade_id": "` + rawCascade + `",
						"prompt_id": "` + rawPrompt + `"
					},
					"contents": [{"role": "user", "parts": [{"text": "."}]}]
				}
			}`)
		}
		docKA1 := makeKA()
		ApplyAntigravityAgentEnvelopeWithOptions(docKA1, authB, sessID, "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		promptKA1 := docKA1.Get("request.labels.prompt_id").String()
		if promptKA1 == "" || promptKA1 == rawPrompt {
			t.Fatalf("cold keepalive #1 prompt_id = %q, want remapped != %q", promptKA1, rawPrompt)
		}

		// Verify keepalive did not mutate prompt ownership or remap caches using the real ownerScope.
		ownerScopeB := antigravityAgentOwnerScope{
			authID:     authB.ID,
			grantScope: antigravityAgentGrantScope(authB),
		}
		if ownerScopeB.grantScope == "" {
			t.Fatal("expected non-empty grantScope for authB with project_id")
		}
		remapKey := antigravityAgentCascadeRemapKey{
			owner:      ownerScopeB,
			kind:       antigravityAgentIDPrompt,
			rawCascade: rawPrompt,
		}
		antigravityAgentOwnershipMu.Lock()
		_, cachedAfterKA := antigravityAgentCascadeRemaps.Peek(remapKey)
		_, ownerAfterKA := antigravityAgentPromptIDOwners.Peek(promptKA1)
		_, activeAfterKA := antigravityActivePromptOwners[promptKA1]
		antigravityAgentOwnershipMu.Unlock()
		if cachedAfterKA || ownerAfterKA || activeAfterKA {
			t.Fatalf("cold keepalive mutated caches: remap=%v owner=%v active=%v", cachedAfterKA, ownerAfterKA, activeAfterKA)
		}

		docKA2 := makeKA()
		ApplyAntigravityAgentEnvelopeWithOptions(docKA2, authB, sessID, "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		if got := docKA2.Get("request.labels.prompt_id").String(); got != promptKA1 {
			t.Fatalf("cold keepalive #2 prompt_id = %q, want deterministic %q", got, promptKA1)
		}

		docNormal := ojson.NewDocString(`{
			"requestType": "agent",
			"request": {
				"labels": {"cascade_id": "` + rawCascade + `", "prompt_id": "` + rawPrompt + `"},
				"contents": [{"role": "user", "parts": [{"text": "first normal turn"}]}]
			}
		}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docNormal, authB, sessID, "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		if got := docNormal.Get("request.labels.prompt_id").String(); got != promptKA1 {
			t.Fatalf("first normal turn prompt_id = %q, want same deterministic %q as cold keepalive", got, promptKA1)
		}

		// Positive control: first normal turn must populate the exact same remapKey and ownership caches.
		antigravityAgentOwnershipMu.Lock()
		cachedVal, cachedAfterNormal := antigravityAgentCascadeRemaps.Peek(remapKey)
		ownerVal, ownerAfterNormal := antigravityAgentPromptIDOwners.Peek(promptKA1)
		activeVal, activeAfterNormal := antigravityActivePromptOwners[promptKA1]
		antigravityAgentOwnershipMu.Unlock()
		if !cachedAfterNormal || cachedVal != promptKA1 {
			t.Fatalf("normal turn remap cache = (%q, %v), want (%q, true)", cachedVal, cachedAfterNormal, promptKA1)
		}
		if !ownerAfterNormal || ownerVal != ownerScopeB || !activeAfterNormal || activeVal.owner != ownerScopeB {
			t.Fatalf("normal turn prompt ownership not recorded for %+v: lru=(%+v,%v) active=(%+v,%v)",
				ownerScopeB, ownerVal, ownerAfterNormal, activeVal, activeAfterNormal)
		}
	})

	t.Run("isolates cascade and prompt namespaces against identical or NUL-prefixed IDs", func(t *testing.T) {
		authA := &cliproxyauth.Auth{
			ID:       t.Name() + "-A",
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-ns-A"},
		}
		authB := &cliproxyauth.Auth{
			ID:       t.Name() + "-B",
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-ns-B"},
		}
		const rawPrompt = "shared-id-kind-isolation"
		const rawCascadeWithPrefix = "prompt\x00shared-id-kind-isolation"

		// Account A owns rawCascadeWithPrefix (with embedded NUL) as a cascade_id.
		docA := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{},"contents":[{"role":"user","parts":[{"text":"claim cascade on A"}]}]}}`)
		_ = docA.Set("request.labels.cascade_id", rawCascadeWithPrefix)
		if parsed := docA.Get("request.labels.cascade_id").String(); parsed != rawCascadeWithPrefix || !strings.ContainsRune(parsed, '\x00') {
			t.Fatalf("expected valid JSON cascade_id containing NUL, got %q", parsed)
		}
		ApplyAntigravityAgentEnvelopeWithOptions(docA, authA, "sess-ns-A", "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)

		// Account B sends rawCascadeWithPrefix as cascade_id (remapped) AND rawPrompt as prompt_id:
		// cascade and prompt remaps must stay strictly distinct.
		docB := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{},"contents":[{"role":"user","parts":[{"text":"failover on B"}]}]}}`)
		_ = docB.Set("request.labels.cascade_id", rawCascadeWithPrefix)
		_ = docB.Set("request.labels.prompt_id", rawPrompt)
		if parsed := docB.Get("request.labels.cascade_id").String(); parsed != rawCascadeWithPrefix || !strings.ContainsRune(parsed, '\x00') {
			t.Fatalf("expected valid JSON cascade_id containing NUL on docB, got %q", parsed)
		}
		ApplyAntigravityAgentEnvelopeWithOptions(docB, authB, "sess-ns-B", "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		cascB := docB.Get("request.labels.cascade_id").String()
		promptB := docB.Get("request.labels.prompt_id").String()
		if cascB == "" || promptB == "" || cascB == promptB {
			t.Fatalf("cascade/prompt remap collision: cascade=%q prompt=%q", cascB, promptB)
		}

		// Account A owning a cascade_id equal to sharedID must NOT trigger prompt ownership conflict on Account B.
		const sharedID = "77777777-8888-4999-8aaa-bbbbbbbbbbbb"
		docAShared := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"cascade_id":"` + sharedID + `"},"contents":[{"role":"user","parts":[{"text":"A cascade"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docAShared, authA, "sess-ns-shared-A", "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)

		docBPrompt := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"prompt_id":"` + sharedID + `"},"contents":[{"role":"user","parts":[{"text":"B prompt"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docBPrompt, authB, "sess-ns-shared-B", "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		if got := docBPrompt.Get("request.labels.prompt_id").String(); got != sharedID {
			t.Fatalf("cascade ownership leaked into prompt namespace: got %q, want %q", got, sharedID)
		}
	})

	t.Run("active session retains established prompt remap even after global remap LRU eviction", func(t *testing.T) {
		authB := &cliproxyauth.Auth{
			ID:       t.Name() + "-B",
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-lru-evict-B"},
		}
		const (
			rawCascade = "12121212-1111-4111-8111-111111111111"
			rawPrompt  = "34343434-2222-4222-8222-222222222222"
		)
		antigravityAgentOwnershipMu.Lock()
		prevRemaps := antigravityAgentCascadeRemaps
		antigravityAgentCascadeRemaps = cache.NewBoundedLRU[antigravityAgentCascadeRemapKey, string](2, nil)
		antigravityAgentOwnershipMu.Unlock()
		defer func() {
			antigravityAgentOwnershipMu.Lock()
			antigravityAgentCascadeRemaps = prevRemaps
			antigravityAgentOwnershipMu.Unlock()
		}()

		docB1 := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"cascade_id":"` + rawCascade + `","prompt_id":"` + rawPrompt + `"},"contents":[{"role":"user","parts":[{"text":"turn 1"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docB1, authB, "sess-lru-evict-B", "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		cascadeB := docB1.Get("request.labels.cascade_id").String()
		promptB1 := docB1.Get("request.labels.prompt_id").String()
		if promptB1 == "" || promptB1 == rawPrompt {
			t.Fatalf("turn 1 prompt_id = %q, want remapped != %q", promptB1, rawPrompt)
		}

		// Churn the small 2-entry global remap LRU so rawPrompt is evicted from antigravityAgentCascadeRemaps.
		ownerScopeB := antigravityAgentOwnerScope{authID: authB.ID, grantScope: antigravityAgentGrantScope(authB)}
		remapKey := antigravityAgentCascadeRemapKey{owner: ownerScopeB, kind: antigravityAgentIDPrompt, rawCascade: rawPrompt}
		antigravityAgentOwnershipMu.Lock()
		for i := 0; i < 4; i++ {
			churnKey := antigravityAgentCascadeRemapKey{
				owner:      antigravityAgentOwnerScope{authID: "churn-" + strconv.Itoa(i)},
				kind:       antigravityAgentIDPrompt,
				rawCascade: "churn-prompt-" + strconv.Itoa(i),
			}
			antigravityAgentCascadeRemaps.GetOrAdd(churnKey, func() string { return "churn-val-" + strconv.Itoa(i) })
		}
		_, stillInGlobalLRU := antigravityAgentCascadeRemaps.Peek(remapKey)
		antigravityAgentOwnershipMu.Unlock()
		if stillInGlobalLRU {
			t.Fatal("expected prompt remap to be evicted from small 2-entry global remap LRU")
		}

		// Even if a second session on Account B natively claims rawPrompt after global LRU eviction,
		// the first active session must still reuse its session-pinned promptB1 remap.
		docBOther := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"prompt_id":"` + rawPrompt + `"},"contents":[{"role":"user","parts":[{"text":"other B session claims rawPrompt"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docBOther, authB, "sess-lru-evict-B-other", "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		if got := docBOther.Get("request.labels.prompt_id").String(); got != rawPrompt {
			t.Fatalf("second B session native claim prompt_id = %q, want %q", got, rawPrompt)
		}

		// Follow-up turn on the first active session carrying Account B's own cascade must still reuse promptB1.
		docB2 := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"cascade_id":"` + cascadeB + `","prompt_id":"` + rawPrompt + `"},"contents":[{"role":"user","parts":[{"text":"turn 2 after LRU eviction"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docB2, authB, "sess-lru-evict-B", "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		if got := docB2.Get("request.labels.prompt_id").String(); got != promptB1 {
			t.Fatalf("turn 2 after global LRU eviction and sibling claim prompt_id = %q, want session-pinned %q", got, promptB1)
		}
	})

	t.Run("avoids collision with emitted root_cascade_id and parent_cascade_id on prompt-only conflict", func(t *testing.T) {
		authB := &cliproxyauth.Auth{
			ID:       t.Name() + "-B",
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-avoid-B"},
		}
		const (
			rawCascade = "56565656-1111-4111-8111-111111111111"
			rawPrompt  = "78787878-2222-4222-8222-222222222222"
		)
		docB1 := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"cascade_id":"` + rawCascade + `","prompt_id":"` + rawPrompt + `"},"contents":[{"role":"user","parts":[{"text":"establish remap"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docB1, authB, "sess-avoid-B", "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		cascadeB := docB1.Get("request.labels.cascade_id").String()
		cachedPromptB := docB1.Get("request.labels.prompt_id").String()

		// Turn 2: Account B's own cascade (idOwnerConflict=false) + root_cascade_id equal to cachedPromptB.
		docRootCollide := ojson.NewDocString(`{
			"requestType": "agent",
			"request": {
				"labels": {"cascade_id": "` + cascadeB + `", "root_cascade_id": "` + cachedPromptB + `", "prompt_id": "` + rawPrompt + `"},
				"contents": [{"role": "user", "parts": [{"text": "root collision"}]}]
			}
		}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docRootCollide, authB, "sess-avoid-B", "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		gotAfterRoot := docRootCollide.Get("request.labels.prompt_id").String()
		if gotAfterRoot == "" || gotAfterRoot == rawPrompt || gotAfterRoot == cachedPromptB {
			t.Fatalf("prompt_id collided with emitted root_cascade_id: got %q, root=%q raw=%q", gotAfterRoot, cachedPromptB, rawPrompt)
		}

		// Turn 3: Account B's own cascade (idOwnerConflict=false) + parent_cascade_id equal to gotAfterRoot.
		docParentCollide := ojson.NewDocString(`{
			"requestType": "agent",
			"request": {
				"labels": {"cascade_id": "` + cascadeB + `", "parent_cascade_id": "` + gotAfterRoot + `", "prompt_id": "` + rawPrompt + `"},
				"contents": [{"role": "user", "parts": [{"text": "parent collision"}]}]
			}
		}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docParentCollide, authB, "sess-avoid-B", "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		gotAfterParent := docParentCollide.Get("request.labels.prompt_id").String()
		if gotAfterParent == "" || gotAfterParent == rawPrompt || gotAfterParent == gotAfterRoot {
			t.Fatalf("prompt_id collided with emitted parent_cascade_id: got %q, parent=%q raw=%q", gotAfterParent, gotAfterRoot, rawPrompt)
		}
	})

	t.Run("skips salt when deterministic prompt candidate is owned by foreign credential", func(t *testing.T) {
		runID := uuid.NewString()
		authA := &cliproxyauth.Auth{
			ID:       t.Name() + "-A-" + runID,
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-salt-A-" + runID},
		}
		authB := &cliproxyauth.Auth{
			ID:       t.Name() + "-B-" + runID,
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-salt-B-" + runID},
		}
		rawCascade := uuid.NewString()
		rawPrompt := uuid.NewString()
		sessA := "sess-salt-A-" + runID
		sessB := "sess-salt-B-" + runID
		// Step 1: Cold keepalive on B emits salt=0 candidate P0 without claiming ownership.
		docKA1 := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"prompt_cache_keep_alive":"true","cascade_id":"` + rawCascade + `","prompt_id":"` + rawPrompt + `"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docKA1, authB, sessB, "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		candidateP0 := docKA1.Get("request.labels.prompt_id").String()
		if candidateP0 == "" || candidateP0 == rawPrompt {
			t.Fatalf("cold keepalive P0 = %q, want remapped != %q", candidateP0, rawPrompt)
		}

		// Step 2: Account A natively claims P0 as its own prompt_id.
		docA := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"prompt_id":"` + candidateP0 + `"},"contents":[{"role":"user","parts":[{"text":"A claims P0"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docA, authA, sessA, "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		if got := docA.Get("request.labels.prompt_id").String(); got != candidateP0 {
			t.Fatalf("authA native claim prompt_id = %q, want %q", got, candidateP0)
		}

		// Step 3: Cold keepalive on B must skip foreign-owned P0 (staying read-only) and match the first normal turn.
		docKA2 := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"prompt_cache_keep_alive":"true","cascade_id":"` + rawCascade + `","prompt_id":"` + rawPrompt + `"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docKA2, authB, sessB, "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		candidateP1KA := docKA2.Get("request.labels.prompt_id").String()
		if candidateP1KA == "" || candidateP1KA == rawPrompt || candidateP1KA == candidateP0 {
			t.Fatalf("keepalive after A claimed P0 = %q, must skip foreign P0=%q and raw=%q", candidateP1KA, candidateP0, rawPrompt)
		}
		ownerScopeB := antigravityAgentOwnerScope{authID: authB.ID, grantScope: antigravityAgentGrantScope(authB)}
		remapKey := antigravityAgentCascadeRemapKey{owner: ownerScopeB, kind: antigravityAgentIDPrompt, rawCascade: rawPrompt}
		antigravityAgentOwnershipMu.Lock()
		_, cachedAfterKA2 := antigravityAgentCascadeRemaps.Peek(remapKey)
		antigravityAgentOwnershipMu.Unlock()
		if cachedAfterKA2 {
			t.Fatal("keepalive mutated remap cache while skipping foreign-owned P0")
		}

		docBNormal := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"cascade_id":"` + rawCascade + `","prompt_id":"` + rawPrompt + `"},"contents":[{"role":"user","parts":[{"text":"B normal turn"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docBNormal, authB, sessB, "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		if got := docBNormal.Get("request.labels.prompt_id").String(); got != candidateP1KA || got == candidateP0 {
			t.Fatalf("B normal turn prompt_id = %q, want %q (distinct from foreign P0=%q)", got, candidateP1KA, candidateP0)
		}
	})
}

func TestApplyAntigravityAgentEnvelopePerIDHierarchyOwnershipAndRemapReuse(t *testing.T) {
	t.Run("preserves self-owned root_cascade_id and parent_cascade_id when subagent cascade fails over", func(t *testing.T) {
		runID := uuid.NewString()
		authA := &cliproxyauth.Auth{
			ID:       t.Name() + "-A-" + runID,
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-hier-A-" + runID},
		}
		authB := &cliproxyauth.Auth{
			ID:       t.Name() + "-B-" + runID,
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-hier-B-" + runID},
		}
		rootB := uuid.NewString()
		parentB := uuid.NewString()
		childCascA := uuid.NewString()
		childTrajA := uuid.NewString()

		// Account B owns rootB and parentB from prior parent/mid-level turns.
		docBRoot := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"cascade_id":"` + rootB + `","root_cascade_id":"` + rootB + `"},"contents":[{"role":"user","parts":[{"text":"root on B"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docBRoot, authB, "sess-hier-B-root-"+runID, "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		docBParent := ojson.NewDocString(`{"requestType":"custom_agent","request":{"labels":{"cascade_id":"` + parentB + `","root_cascade_id":"` + rootB + `","parent_cascade_id":"` + rootB + `"},"contents":[{"role":"user","parts":[{"text":"parent on B"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docBParent, authB, "sess-hier-B-parent-"+runID, "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)

		// Account A owns childCascA and childTrajA.
		docAChild := ojson.NewDocString(`{"requestType":"custom_agent","request":{"labels":{"cascade_id":"` + childCascA + `","trajectory_id":"` + childTrajA + `"},"contents":[{"role":"user","parts":[{"text":"child on A"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docAChild, authA, "sess-hier-A-child-"+runID, "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)

		// Subagent fails over from Account A to Account B carrying Account A's child cascade/trajectory
		// together with Account B's already self-owned root_cascade_id and parent_cascade_id.
		docFailover := ojson.NewDocString(`{
			"requestType": "custom_agent",
			"request": {
				"labels": {
					"cascade_id": "` + childCascA + `",
					"root_cascade_id": "` + rootB + `",
					"parent_cascade_id": "` + parentB + `",
					"trajectory_id": "` + childTrajA + `"
				},
				"contents": [{"role": "user", "parts": [{"text": "subagent failover"}]}]
			}
		}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docFailover, authB, "sess-hier-B-child-"+runID, "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)

		gotCasc := docFailover.Get("request.labels.cascade_id").String()
		gotRoot := docFailover.Get("request.labels.root_cascade_id").String()
		gotParent := docFailover.Get("request.labels.parent_cascade_id").String()
		gotTraj := docFailover.Get("request.labels.trajectory_id").String()

		if gotCasc == "" || gotCasc == childCascA || gotCasc == rootB || gotCasc == parentB {
			t.Fatalf("failover cascade_id = %q, want remapped away from A %q and distinct from B root/parent (%q, %q)", gotCasc, childCascA, rootB, parentB)
		}
		if gotTraj == "" || gotTraj == childTrajA {
			t.Fatalf("failover trajectory_id = %q, want remapped away from A %q", gotTraj, childTrajA)
		}
		if gotRoot != rootB {
			t.Fatalf("failover root_cascade_id = %q, want preserved self-owned %q", gotRoot, rootB)
		}
		if gotParent != parentB {
			t.Fatalf("failover parent_cascade_id = %q, want preserved self-owned %q", gotParent, parentB)
		}

		// Cold subagent failover (forceFailover=true): unclaimed child cascade must still be remapped
		// even when root_cascade_id is already owned by Account B.
		coldChild := uuid.NewString()
		docColdSub := ojson.NewDocString(`{"requestType":"custom_agent","request":{"labels":{"cascade_id":"` + coldChild + `","root_cascade_id":"` + rootB + `"},"contents":[{"role":"user","parts":[{"text":"cold subagent"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docColdSub, authB, "sess-hier-B-cold-child-"+runID, "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		if got := docColdSub.Get("request.labels.cascade_id").String(); got == "" || got == coldChild || got == rootB {
			t.Fatalf("cold subagent failover cascade_id = %q, want remapped != (%q, %q)", got, coldChild, rootB)
		}
		if got := docColdSub.Get("request.labels.root_cascade_id").String(); got != rootB {
			t.Fatalf("cold subagent failover root_cascade_id = %q, want preserved self-owned %q", got, rootB)
		}
	})

	t.Run("reuses established cascade root and parent remaps on follow-up turn with forceFailover false", func(t *testing.T) {
		runID := uuid.NewString()
		authB := &cliproxyauth.Auth{
			ID:       t.Name() + "-B-" + runID,
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-reuse-B-" + runID},
		}
		rawCascade := uuid.NewString()
		rawRoot := uuid.NewString()
		rawParent := uuid.NewString()
		rawTraj := uuid.NewString()
		sessB := "sess-reuse-B-" + runID

		// Turn 1: cold failover on Account B establishes remaps without claiming raw foreign IDs in antigravityAgentIDOwners.
		docB1 := ojson.NewDocString(`{
			"requestType": "custom_agent",
			"request": {
				"labels": {
					"cascade_id": "` + rawCascade + `",
					"root_cascade_id": "` + rawRoot + `",
					"parent_cascade_id": "` + rawParent + `",
					"trajectory_id": "` + rawTraj + `"
				},
				"contents": [{"role": "user", "parts": [{"text": "turn 1"}]}]
			}
		}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docB1, authB, sessB, "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)

		cascB := docB1.Get("request.labels.cascade_id").String()
		rootB := docB1.Get("request.labels.root_cascade_id").String()
		parentB := docB1.Get("request.labels.parent_cascade_id").String()
		trajB := docB1.Get("request.labels.trajectory_id").String()
		if cascB == "" || cascB == rawCascade || rootB == "" || rootB == rawRoot || parentB == "" || parentB == rawParent || trajB == "" || trajB == rawTraj {
			t.Fatalf("turn 1 did not remap cold failover IDs: casc=%q root=%q parent=%q traj=%q", cascB, rootB, parentB, trajB)
		}

		// Turn 2a (forceFailover=false): Account B's own cascadeB paired with unclaimed rawRoot and rawParent.
		docB2a := ojson.NewDocString(`{
			"requestType": "custom_agent",
			"request": {
				"labels": {
					"cascade_id": "` + cascB + `",
					"root_cascade_id": "` + rawRoot + `",
					"parent_cascade_id": "` + rawParent + `",
					"trajectory_id": "` + trajB + `"
				},
				"contents": [{"role": "user", "parts": [{"text": "turn 2a"}]}]
			}
		}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docB2a, authB, sessB, "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		if got := docB2a.Get("request.labels.cascade_id").String(); got != cascB {
			t.Fatalf("turn 2a cascade_id = %q, want %q", got, cascB)
		}
		if got := docB2a.Get("request.labels.root_cascade_id").String(); got != rootB {
			t.Fatalf("turn 2a root_cascade_id = %q, want reused remap %q (not raw %q)", got, rootB, rawRoot)
		}
		if got := docB2a.Get("request.labels.parent_cascade_id").String(); got != parentB {
			t.Fatalf("turn 2a parent_cascade_id = %q, want reused remap %q (not raw %q)", got, parentB, rawParent)
		}

		// Turn 2b (forceFailover=false): client resends original rawCascade/rawRoot/rawParent/rawTraj.
		docB2b := ojson.NewDocString(`{
			"requestType": "custom_agent",
			"request": {
				"labels": {
					"cascade_id": "` + rawCascade + `",
					"root_cascade_id": "` + rawRoot + `",
					"parent_cascade_id": "` + rawParent + `",
					"trajectory_id": "` + rawTraj + `"
				},
				"contents": [{"role": "user", "parts": [{"text": "turn 2b"}]}]
			}
		}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docB2b, authB, sessB, "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		if got := docB2b.Get("request.labels.cascade_id").String(); got != cascB {
			t.Fatalf("turn 2b cascade_id = %q, want reused remap %q (not raw %q)", got, cascB, rawCascade)
		}
		if got := docB2b.Get("request.labels.root_cascade_id").String(); got != rootB {
			t.Fatalf("turn 2b root_cascade_id = %q, want reused remap %q (not raw %q)", got, rootB, rawRoot)
		}
		if got := docB2b.Get("request.labels.parent_cascade_id").String(); got != parentB {
			t.Fatalf("turn 2b parent_cascade_id = %q, want reused remap %q (not raw %q)", got, parentB, rawParent)
		}
		if got := docB2b.Get("request.labels.trajectory_id").String(); got != trajB {
			t.Fatalf("turn 2b trajectory_id = %q, want reused remap %q (not raw %q)", got, trajB, rawTraj)
		}

		// Verify none of the raw foreign IDs were claimed as owned by Account B.
		antigravityAgentOwnershipMu.Lock()
		for _, rawID := range []string{rawCascade, rawRoot, rawParent, rawTraj} {
			if _, claimedLRU := antigravityAgentIDOwners.Peek(rawID); claimedLRU {
				antigravityAgentOwnershipMu.Unlock()
				t.Fatalf("raw foreign ID %q was erroneously claimed in antigravityAgentIDOwners", rawID)
			}
			if _, claimedActive := antigravityActiveSessionOwners[rawID]; claimedActive {
				antigravityAgentOwnershipMu.Unlock()
				t.Fatalf("raw foreign ID %q was erroneously pinned in antigravityActiveSessionOwners", rawID)
			}
		}
		antigravityAgentOwnershipMu.Unlock()
	})

	t.Run("active session retains established hierarchy remaps even after global remap LRU eviction", func(t *testing.T) {
		runID := uuid.NewString()
		authB := &cliproxyauth.Auth{
			ID:       t.Name() + "-B-" + runID,
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-hier-lru-B-" + runID},
		}
		rawCascade := uuid.NewString()
		rawRoot := uuid.NewString()
		rawParent := uuid.NewString()
		rawTraj := uuid.NewString()
		sessB := "sess-hier-lru-B-" + runID

		antigravityAgentOwnershipMu.Lock()
		prevRemaps := antigravityAgentCascadeRemaps
		antigravityAgentCascadeRemaps = cache.NewBoundedLRU[antigravityAgentCascadeRemapKey, string](2, nil)
		antigravityAgentOwnershipMu.Unlock()
		defer func() {
			antigravityAgentOwnershipMu.Lock()
			antigravityAgentCascadeRemaps = prevRemaps
			antigravityAgentOwnershipMu.Unlock()
		}()

		docB1 := ojson.NewDocString(`{
			"requestType": "custom_agent",
			"request": {
				"labels": {
					"cascade_id": "` + rawCascade + `",
					"root_cascade_id": "` + rawRoot + `",
					"parent_cascade_id": "` + rawParent + `",
					"trajectory_id": "` + rawTraj + `"
				},
				"contents": [{"role": "user", "parts": [{"text": "turn 1"}]}]
			}
		}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docB1, authB, sessB, "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		cascB := docB1.Get("request.labels.cascade_id").String()
		rootB := docB1.Get("request.labels.root_cascade_id").String()
		parentB := docB1.Get("request.labels.parent_cascade_id").String()
		trajB := docB1.Get("request.labels.trajectory_id").String()

		// Churn the small 2-entry global remap LRU so rawRoot/rawParent/rawCascade/rawTraj are evicted.
		ownerScopeB := antigravityAgentOwnerScope{authID: authB.ID, grantScope: antigravityAgentGrantScope(authB)}
		antigravityAgentOwnershipMu.Lock()
		for i := 0; i < 4; i++ {
			churnKey := antigravityAgentCascadeRemapKey{
				owner:      antigravityAgentOwnerScope{authID: "churn-hier-" + strconv.Itoa(i)},
				kind:       antigravityAgentIDCascade,
				rawCascade: "churn-hier-val-" + strconv.Itoa(i),
			}
			antigravityAgentCascadeRemaps.GetOrAdd(churnKey, func() string { return "churn-mapped-" + strconv.Itoa(i) })
		}
		_, rootInGlobal := antigravityAgentCascadeRemaps.Peek(antigravityAgentCascadeRemapKey{owner: ownerScopeB, kind: antigravityAgentIDCascade, rawCascade: rawRoot})
		_, parentInGlobal := antigravityAgentCascadeRemaps.Peek(antigravityAgentCascadeRemapKey{owner: ownerScopeB, kind: antigravityAgentIDCascade, rawCascade: rawParent})
		antigravityAgentOwnershipMu.Unlock()
		if rootInGlobal || parentInGlobal {
			t.Fatalf("expected hierarchy remaps to be evicted from small global LRU: root=%v parent=%v", rootInGlobal, parentInGlobal)
		}

		// Follow-up turn on the active session (forceFailover=false) with cascadeB + rawRoot + rawParent
		// must still reuse rootB and parentB rather than emitting or claiming rawRoot/rawParent.
		docB2 := ojson.NewDocString(`{
			"requestType": "custom_agent",
			"request": {
				"labels": {
					"cascade_id": "` + cascB + `",
					"root_cascade_id": "` + rawRoot + `",
					"parent_cascade_id": "` + rawParent + `",
					"trajectory_id": "` + trajB + `"
				},
				"contents": [{"role": "user", "parts": [{"text": "turn 2 after eviction"}]}]
			}
		}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docB2, authB, sessB, "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)
		if got := docB2.Get("request.labels.root_cascade_id").String(); got != rootB {
			t.Fatalf("turn 2 after LRU eviction root_cascade_id = %q, want session-pinned %q (not raw %q)", got, rootB, rawRoot)
		}
		if got := docB2.Get("request.labels.parent_cascade_id").String(); got != parentB {
			t.Fatalf("turn 2 after LRU eviction parent_cascade_id = %q, want session-pinned %q (not raw %q)", got, parentB, rawParent)
		}
		antigravityAgentOwnershipMu.Lock()
		_, claimedRootLRU := antigravityAgentIDOwners.Peek(rawRoot)
		_, claimedRootActive := antigravityActiveSessionOwners[rawRoot]
		_, claimedParentLRU := antigravityAgentIDOwners.Peek(rawParent)
		_, claimedParentActive := antigravityActiveSessionOwners[rawParent]
		antigravityAgentOwnershipMu.Unlock()
		if claimedRootLRU || claimedRootActive || claimedParentLRU || claimedParentActive {
			t.Fatalf("raw foreign IDs were erroneously claimed after global LRU eviction: root=(%v,%v) parent=(%v,%v)",
				claimedRootLRU, claimedRootActive, claimedParentLRU, claimedParentActive)
		}
	})
}

func TestApplyAntigravityAgentEnvelopeColdFailoverKeepaliveDeterminismAndParentAvoid(t *testing.T) {
	t.Run("cold failover keepalives stay read-only and derive identical deterministic hierarchy IDs matching first normal turn", func(t *testing.T) {
		runID := uuid.NewString()
		authB := &cliproxyauth.Auth{
			ID:       t.Name() + "-B-" + runID,
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-cold-ka-casc-" + runID},
		}
		rawCascade := uuid.NewString()
		rawRoot := uuid.NewString()
		rawParent := uuid.NewString()
		rawTraj := uuid.NewString()
		sessID := "sess-cold-ka-casc-" + runID

		makeKA := func() *ojson.Doc {
			return ojson.NewDocString(`{
				"requestType": "custom_agent",
				"request": {
					"labels": {
						"prompt_cache_keep_alive": "true",
						"cascade_id": "` + rawCascade + `",
						"root_cascade_id": "` + rawRoot + `",
						"parent_cascade_id": "` + rawParent + `",
						"trajectory_id": "` + rawTraj + `",
						"request_id": "` + rawTraj + `-keepalive-1"
					},
					"contents": [{"role": "user", "parts": [{"text": "."}]}]
				}
			}`)
		}

		docKA1 := makeKA()
		ApplyAntigravityAgentEnvelopeWithOptions(docKA1, authB, sessID, "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		casc1 := docKA1.Get("request.labels.cascade_id").String()
		root1 := docKA1.Get("request.labels.root_cascade_id").String()
		parent1 := docKA1.Get("request.labels.parent_cascade_id").String()
		traj1 := docKA1.Get("request.labels.trajectory_id").String()
		if casc1 == "" || casc1 == rawCascade || root1 == "" || root1 == rawRoot || parent1 == "" || parent1 == rawParent || traj1 == "" || traj1 == rawTraj {
			t.Fatalf("cold keepalive #1 did not remap IDs: casc=%q root=%q parent=%q traj=%q", casc1, root1, parent1, traj1)
		}
		if casc1 == root1 || casc1 == parent1 || root1 == parent1 {
			t.Fatalf("cold keepalive #1 hierarchy IDs collided: casc=%q root=%q parent=%q", casc1, root1, parent1)
		}

		// Verify cold keepalive remained strictly read-only.
		ownerScopeB := antigravityAgentOwnerScope{authID: authB.ID, grantScope: antigravityAgentGrantScope(authB)}
		antigravityAgentOwnershipMu.Lock()
		_, cachedCasc := antigravityAgentCascadeRemaps.Peek(antigravityAgentCascadeRemapKey{owner: ownerScopeB, kind: antigravityAgentIDCascade, rawCascade: rawCascade})
		_, cachedRoot := antigravityAgentCascadeRemaps.Peek(antigravityAgentCascadeRemapKey{owner: ownerScopeB, kind: antigravityAgentIDCascade, rawCascade: rawRoot})
		_, cachedParent := antigravityAgentCascadeRemaps.Peek(antigravityAgentCascadeRemapKey{owner: ownerScopeB, kind: antigravityAgentIDCascade, rawCascade: rawParent})
		_, cachedTraj := antigravityAgentCascadeRemaps.Peek(antigravityAgentCascadeRemapKey{owner: ownerScopeB, kind: antigravityAgentIDTrajectory, rawCascade: rawTraj})
		_, ownedCasc := antigravityAgentIDOwners.Peek(casc1)
		_, activeCasc := antigravityActiveSessionOwners[casc1]
		_, ownedTraj := antigravityAgentIDOwners.Peek(traj1)
		_, activeTraj := antigravityActiveSessionOwners[traj1]
		antigravityAgentOwnershipMu.Unlock()
		if cachedCasc || cachedRoot || cachedParent || cachedTraj || ownedCasc || activeCasc || ownedTraj || activeTraj {
			t.Fatalf("cold keepalive mutated caches: casc=%v root=%v parent=%v traj=%v ownedCasc=%v activeCasc=%v ownedTraj=%v activeTraj=%v",
				cachedCasc, cachedRoot, cachedParent, cachedTraj, ownedCasc, activeCasc, ownedTraj, activeTraj)
		}

		// Second cold keepalive ping must produce identical deterministic IDs.
		docKA2 := makeKA()
		ApplyAntigravityAgentEnvelopeWithOptions(docKA2, authB, sessID, "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		if docKA2.Get("request.labels.cascade_id").String() != casc1 ||
			docKA2.Get("request.labels.root_cascade_id").String() != root1 ||
			docKA2.Get("request.labels.parent_cascade_id").String() != parent1 ||
			docKA2.Get("request.labels.trajectory_id").String() != traj1 {
			t.Fatalf("cold keepalive #2 drifted: got (%q, %q, %q, %q), want (%q, %q, %q, %q)",
				docKA2.Get("request.labels.cascade_id").String(),
				docKA2.Get("request.labels.root_cascade_id").String(),
				docKA2.Get("request.labels.parent_cascade_id").String(),
				docKA2.Get("request.labels.trajectory_id").String(),
				casc1, root1, parent1, traj1)
		}

		// First normal turn must match the exact deterministic IDs emitted by cold keepalives.
		docNormal := ojson.NewDocString(`{
			"requestType": "custom_agent",
			"request": {
				"labels": {
					"cascade_id": "` + rawCascade + `",
					"root_cascade_id": "` + rawRoot + `",
					"parent_cascade_id": "` + rawParent + `",
					"trajectory_id": "` + rawTraj + `"
				},
				"contents": [{"role": "user", "parts": [{"text": "first normal turn"}]}]
			}
		}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docNormal, authB, sessID, "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		if docNormal.Get("request.labels.cascade_id").String() != casc1 ||
			docNormal.Get("request.labels.root_cascade_id").String() != root1 ||
			docNormal.Get("request.labels.parent_cascade_id").String() != parent1 ||
			docNormal.Get("request.labels.trajectory_id").String() != traj1 {
			t.Fatalf("first normal turn drifted from cold keepalive: got (%q, %q, %q, %q), want (%q, %q, %q, %q)",
				docNormal.Get("request.labels.cascade_id").String(),
				docNormal.Get("request.labels.root_cascade_id").String(),
				docNormal.Get("request.labels.parent_cascade_id").String(),
				docNormal.Get("request.labels.trajectory_id").String(),
				casc1, root1, parent1, traj1)
		}
	})

	t.Run("skips salt when deterministic cascade candidate is owned by foreign credential", func(t *testing.T) {
		runID := uuid.NewString()
		authA := &cliproxyauth.Auth{
			ID:       t.Name() + "-A-" + runID,
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-salt-casc-A-" + runID},
		}
		authB := &cliproxyauth.Auth{
			ID:       t.Name() + "-B-" + runID,
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-salt-casc-B-" + runID},
		}
		rawCascade := uuid.NewString()
		sessA := "sess-salt-casc-A-" + runID
		sessB := "sess-salt-casc-B-" + runID

		docKA1 := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"prompt_cache_keep_alive":"true","cascade_id":"` + rawCascade + `"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docKA1, authB, sessB, "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		candidateC0 := docKA1.Get("request.labels.cascade_id").String()
		if candidateC0 == "" || candidateC0 == rawCascade {
			t.Fatalf("cold keepalive C0 = %q, want remapped != %q", candidateC0, rawCascade)
		}

		// Account A natively claims C0 as its own cascade_id.
		docA := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"cascade_id":"` + candidateC0 + `"},"contents":[{"role":"user","parts":[{"text":"A claims C0"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docA, authA, sessA, "gemini-4-carbon-high", "MODEL_GEMINI_4C", false)

		// Cold keepalive #2 on Account B must skip foreign-owned C0 and match the first normal turn.
		docKA2 := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"prompt_cache_keep_alive":"true","cascade_id":"` + rawCascade + `"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docKA2, authB, sessB, "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		candidateC1 := docKA2.Get("request.labels.cascade_id").String()
		if candidateC1 == "" || candidateC1 == rawCascade || candidateC1 == candidateC0 {
			t.Fatalf("keepalive after A claimed C0 = %q, must skip foreign C0=%q and raw=%q", candidateC1, candidateC0, rawCascade)
		}

		trajKA2 := docKA2.Get("request.labels.trajectory_id").String()
		docBNormal := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"cascade_id":"` + rawCascade + `"},"contents":[{"role":"user","parts":[{"text":"B normal"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docBNormal, authB, sessB, "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		if got := docBNormal.Get("request.labels.cascade_id").String(); got != candidateC1 || got == candidateC0 {
			t.Fatalf("B normal turn cascade_id = %q, want %q (distinct from foreign C0=%q)", got, candidateC1, candidateC0)
		}
		if got := docBNormal.Get("request.labels.trajectory_id").String(); got == "" || got != trajKA2 {
			t.Fatalf("B normal turn omitted-trajectory trajectory_id = %q, want deterministic %q matching cold keepalive", got, trajKA2)
		}
	})

	t.Run("incomingParent remap avoids effectiveRoot as well as effectiveCascade", func(t *testing.T) {
		runID := uuid.NewString()
		authB := &cliproxyauth.Auth{
			ID:       t.Name() + "-B-" + runID,
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-parent-avoid-" + runID},
		}
		rawCascade := uuid.NewString()
		rawRoot := uuid.NewString()
		rawParent := uuid.NewString()
		forcedRoot := uuid.NewString()

		// Pre-seed remap cache so rawRoot -> forcedRoot AND stale rawParent -> forcedRoot.
		// Since incomingParent != incomingRoot, remapping incomingParent must treat effectiveRoot
		// (forcedRoot) as an avoided collision and pick a distinct UUID.
		ownerScopeB := antigravityAgentOwnerScope{authID: authB.ID, grantScope: antigravityAgentGrantScope(authB)}
		antigravityAgentOwnershipMu.Lock()
		antigravityAgentCascadeRemaps.GetOrAdd(antigravityAgentCascadeRemapKey{owner: ownerScopeB, kind: antigravityAgentIDCascade, rawCascade: rawRoot}, func() string { return forcedRoot })
		antigravityAgentCascadeRemaps.GetOrAdd(antigravityAgentCascadeRemapKey{owner: ownerScopeB, kind: antigravityAgentIDCascade, rawCascade: rawParent}, func() string { return forcedRoot })
		antigravityAgentOwnershipMu.Unlock()

		doc := ojson.NewDocString(`{
			"requestType": "custom_agent",
			"request": {
				"labels": {
					"cascade_id": "` + rawCascade + `",
					"root_cascade_id": "` + rawRoot + `",
					"parent_cascade_id": "` + rawParent + `"
				},
				"contents": [{"role": "user", "parts": [{"text": "avoid root"}]}]
			}
		}`)
		ApplyAntigravityAgentEnvelopeWithOptions(doc, authB, "sess-parent-avoid-"+runID, "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)

		gotCasc := doc.Get("request.labels.cascade_id").String()
		gotRoot := doc.Get("request.labels.root_cascade_id").String()
		gotParent := doc.Get("request.labels.parent_cascade_id").String()
		if gotRoot != forcedRoot {
			t.Fatalf("root_cascade_id = %q, want %q", gotRoot, forcedRoot)
		}
		if gotParent == "" || gotParent == rawParent || gotParent == gotCasc || gotParent == gotRoot {
			t.Fatalf("parent_cascade_id = %q collided with raw=%q, cascade=%q, or root=%q", gotParent, rawParent, gotCasc, gotRoot)
		}
	})

	t.Run("cold failover keepalives without incoming cascade_id derive identical deterministic cascade trajectory and sessionId matching first normal turn", func(t *testing.T) {
		runID := uuid.NewString()
		authB := &cliproxyauth.Auth{
			ID:       t.Name() + "-B-" + runID,
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-cold-nocasc-B-" + runID},
		}
		rawRoot := uuid.NewString()
		sessID := "sess-cold-nocasc-B-" + runID

		makeKA := func() *ojson.Doc {
			return ojson.NewDocString(`{
				"requestType": "custom_agent",
				"request": {
					"labels": {
						"prompt_cache_keep_alive": "true",
						"root_cascade_id": "` + rawRoot + `"
					},
					"contents": [{"role": "user", "parts": [{"text": "."}]}]
				}
			}`)
		}

		docKA1 := makeKA()
		ApplyAntigravityAgentEnvelopeWithOptions(docKA1, authB, sessID, "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		casc1 := docKA1.Get("request.labels.cascade_id").String()
		root1 := docKA1.Get("request.labels.root_cascade_id").String()
		traj1 := docKA1.Get("request.labels.trajectory_id").String()
		sessHash1 := docKA1.Get("request.sessionId").String()
		if casc1 == "" || root1 == "" || root1 == rawRoot || casc1 == root1 || casc1 == rawRoot || traj1 == "" {
			t.Fatalf("cold keepalive #1 invalid IDs: casc=%q root=%q traj=%q rawRoot=%q", casc1, root1, traj1, rawRoot)
		}
		if wantSess := HashAntigravitySessionID([]byte(casc1)); sessHash1 != wantSess {
			t.Fatalf("cold keepalive #1 request.sessionId = %q, want %q", sessHash1, wantSess)
		}

		// Cold keepalive must remain strictly read-only.
		ownerScopeB := antigravityAgentOwnerScope{authID: authB.ID, grantScope: antigravityAgentGrantScope(authB)}
		antigravityAgentOwnershipMu.Lock()
		_, cachedRoot := antigravityAgentCascadeRemaps.Peek(antigravityAgentCascadeRemapKey{owner: ownerScopeB, kind: antigravityAgentIDCascade, rawCascade: rawRoot})
		_, ownedCasc := antigravityAgentIDOwners.Peek(casc1)
		_, activeCasc := antigravityActiveSessionOwners[casc1]
		antigravityAgentOwnershipMu.Unlock()
		if cachedRoot || ownedCasc || activeCasc {
			t.Fatalf("cold keepalive without cascade_id mutated caches: cachedRoot=%v ownedCasc=%v activeCasc=%v", cachedRoot, ownedCasc, activeCasc)
		}

		// Second cold keepalive ping must produce identical cascade_id, root_cascade_id, trajectory_id, and sessionId.
		docKA2 := makeKA()
		ApplyAntigravityAgentEnvelopeWithOptions(docKA2, authB, sessID, "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		if docKA2.Get("request.labels.cascade_id").String() != casc1 ||
			docKA2.Get("request.labels.root_cascade_id").String() != root1 ||
			docKA2.Get("request.labels.trajectory_id").String() != traj1 ||
			docKA2.Get("request.sessionId").String() != sessHash1 {
			t.Fatalf("cold keepalive #2 drifted: got (%q, %q, %q, %q), want (%q, %q, %q, %q)",
				docKA2.Get("request.labels.cascade_id").String(),
				docKA2.Get("request.labels.root_cascade_id").String(),
				docKA2.Get("request.labels.trajectory_id").String(),
				docKA2.Get("request.sessionId").String(),
				casc1, root1, traj1, sessHash1)
		}

		// First normal turn must match the exact IDs emitted by both cold keepalives.
		docNormal := ojson.NewDocString(`{
			"requestType": "custom_agent",
			"request": {
				"labels": {
					"root_cascade_id": "` + rawRoot + `"
				},
				"contents": [{"role": "user", "parts": [{"text": "first normal turn"}]}]
			}
		}`)
		ApplyAntigravityAgentEnvelopeWithOptions(docNormal, authB, sessID, "gemini-4-carbon-high", "MODEL_GEMINI_4C", true)
		if docNormal.Get("request.labels.cascade_id").String() != casc1 ||
			docNormal.Get("request.labels.root_cascade_id").String() != root1 ||
			docNormal.Get("request.labels.trajectory_id").String() != traj1 ||
			docNormal.Get("request.sessionId").String() != sessHash1 {
			t.Fatalf("first normal turn drifted from cold keepalive: got (%q, %q, %q, %q), want (%q, %q, %q, %q)",
				docNormal.Get("request.labels.cascade_id").String(),
				docNormal.Get("request.labels.root_cascade_id").String(),
				docNormal.Get("request.labels.trajectory_id").String(),
				docNormal.Get("request.sessionId").String(),
				casc1, root1, traj1, sessHash1)
		}
	})
}

func TestAntigravityAgentProgressRoleNormalizationAndNullFunctionResponse(t *testing.T) {
	contents := ojson.Parse(`[
		{"role": "user", "parts": [{"text": "hello", "functionResponse": null}]},
		{"role": "MODEL", "parts": [{"text": "reply 1", "functionResponse": null}]},
		{"role": "user", "parts": [{"text": "next", "function_response": null}]},
		{"role": " assistant ", "parts": [{"text": "reply 2", "function_response": null}]},
		{"role": "model", "parts": [{"functionResponse": {"name": "search", "response": {"ok": true}}}]},
		{"role": "user", "parts": [{"function_response": {"name": "fetch", "response": {"ok": true}}}]}
	]`)
	turns, results := antigravityAgentProgress(contents)
	if turns != 2 || results != 2 {
		t.Fatalf("antigravityAgentProgress() = (turns=%d, results=%d), want (turns=2, results=2)", turns, results)
	}

	// Verify envelope request_id, last_step_index, and requestId reflect the corrected turns/results.
	auth := &cliproxyauth.Auth{
		ID:       t.Name(),
		Provider: "antigravity",
		Metadata: map[string]any{"project_id": "proj-progress"},
	}
	doc := ojson.NewDocString(`{
		"requestType": "agent",
		"request": {
			"contents": [
				{"role": "user", "parts": [{"text": "q1", "functionResponse": null}]},
				{"role": "MODEL", "parts": [{"text": "a1", "functionResponse": null}]},
				{"role": "user", "parts": [{"text": "q2"}]}
			]
		}
	}`)
	ApplyAntigravityAgentEnvelope(doc, auth, "sess-progress-null", "gemini-4-carbon-high", "MODEL_GEMINI_4C")
	traj := doc.Get("request.labels.trajectory_id").String()
	if got := doc.Get("request.labels.request_id").String(); got != traj+"-1" {
		t.Fatalf("request.labels.request_id = %q, want %q", got, traj+"-1")
	}
	if got := doc.Get("request.labels.last_step_index").String(); got != "1" {
		t.Fatalf("request.labels.last_step_index = %q, want %q", got, "1")
	}
	if reqID := doc.Get("requestId").String(); !strings.HasSuffix(reqID, "/2") {
		t.Fatalf("requestId = %q, want suffix /2 (lastStep+1)", reqID)
	}
}

func TestAntigravityAgentEnvelopeStableIDsAreDeterministic(t *testing.T) {
	auth := &cliproxyauth.Auth{ID: "stable-auth", RegistrationEpoch: 1, Metadata: map[string]any{"project_id": "p"}}
	grant := cliproxyauth.AntigravityAuthGrantFingerprint(auth)
	if grant == "" {
		grant = antigravityAgentGrantScope(auth)
	}
	wantID := func(kind string) string {
		identity := fmt.Sprintf("%q/%q/%q/%q/%q", auth.ID, "", grant, "stable-session", kind)
		return uuid.NewSHA1(uuid.NameSpaceOID, []byte(identity)).String()
	}
	build := func() ojson.Result {
		doc := ojson.NewDocString(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithStableIDs(doc, auth, "stable-session", "gemini-3-flash", "", false, false, true)
		return doc.Get("request.labels")
	}
	first := build()
	if got := first.Get("cascade_id").String(); got != wantID("cascade") {
		t.Fatalf("stable cascade = %q, want %q", got, wantID("cascade"))
	}
	if got := first.Get("trajectory_id").String(); got != wantID("trajectory") {
		t.Fatalf("stable trajectory = %q, want %q", got, wantID("trajectory"))
	}
	second := build()
	if second.Get("cascade_id").String() != first.Get("cascade_id").String() || second.Get("trajectory_id").String() != first.Get("trajectory_id").String() {
		t.Fatalf("stable IDs changed between calls: %s vs %s", first.Raw, second.Raw)
	}
	// Simulate a CPA restart or session-cache eviction: drop the session and
	// the wire-key alias, then rebuild from the same downstream session.
	key := antigravityAgentSessionKey{sessionID: "stable-session", authID: auth.ID, epoch: auth.RegistrationEpoch, grantScope: grant}
	antigravityAgentSessions.Delete(key)
	antigravityAgentSessionAliases.Delete(key)
	third := build()
	if third.Get("cascade_id").String() != first.Get("cascade_id").String() || third.Get("trajectory_id").String() != first.Get("trajectory_id").String() {
		t.Fatalf("stable IDs changed after eviction: %s vs %s", first.Raw, third.Raw)
	}
}

func TestAntigravityAgentEnvelopeStableIDsRequireOwnerScope(t *testing.T) {
	labelsFor := func(auth *cliproxyauth.Auth) ojson.Result {
		doc := ojson.NewDocString(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`)
		ApplyAntigravityAgentEnvelopeWithStableIDs(doc, auth, t.Name(), "gemini-3-flash", "", false, true, true)
		return doc.Get("request.labels")
	}
	// A new registration epoch must not recover IDs generated without an
	// owner scope, even when both the credential ID and session ID match.
	unscoped1 := labelsFor(&cliproxyauth.Auth{ID: t.Name(), RegistrationEpoch: 1})
	unscoped2 := labelsFor(&cliproxyauth.Auth{ID: t.Name(), RegistrationEpoch: 2})
	// Conversely, distinct authorized grants using the same credential ID,
	// epoch and session must not recover one another's session IDs.
	scoped1 := labelsFor(&cliproxyauth.Auth{ID: t.Name(), RegistrationEpoch: 3, Metadata: map[string]any{"refresh_token": "test-grant-a"}})
	scoped2 := labelsFor(&cliproxyauth.Auth{ID: t.Name(), RegistrationEpoch: 3, Metadata: map[string]any{"refresh_token": "test-grant-b"}})
	for _, field := range []string{"cascade_id", "trajectory_id"} {
		for _, pair := range [][2]ojson.Result{{unscoped1, unscoped2}, {scoped1, scoped2}} {
			a, b := pair[0].Get(field).String(), pair[1].Get(field).String()
			if a == "" || b == "" || a == b {
				t.Fatalf("%s must be present and distinct across owners or unscoped epochs: %q vs %q", field, a, b)
			}
		}
	}
}
