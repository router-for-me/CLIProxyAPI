package helps

import (
	"slices"
	"strconv"
	"strings"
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
	prevSessions := antigravityAgentSessions
	antigravityAgentSessions = cache.NewBoundedLRU[antigravityAgentSessionKey, *antigravityAgentSession](2, nil)
	t.Cleanup(func() {
		antigravityAgentSessions = prevSessions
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
