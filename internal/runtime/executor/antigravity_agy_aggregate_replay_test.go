package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	internalcache "github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAGYAggregateReplayRejectsAmbiguousOrChangedPair(t *testing.T) {
	const id = "native-fixture"
	const name = "note"
	const args = `{"priority":1}`
	sig := strings.Repeat("p", 128)
	stable := util.GeminiClaudeToolUseID(id, name, args)
	const callPath = "request.contents.1.parts.0.functionCall"
	const resultPath = "request.contents.2.parts.0.functionResponse"
	original := ojson.NewDocString(`{"request":{"tools":[{"functionDeclarations":[{"name":"note"}]}],"contents":[{"role":"user","parts":[{"text":"first"}]},{"role":"model","parts":[{"functionCall":{"name":"note","args":{"priority":1}}}]},{"role":"user","parts":[{"functionResponse":{"name":"note","response":{"result":"fixture"}}}]}]}}`)
	_ = original.Set(callPath+".id", stable)
	_ = original.Set(resultPath+".id", stable)
	raw := ojson.NewDoc(buildAntigravityFunctionCallPartItem(1, 0, 0, ojson.Parse(`{"name":"call_mcp_tool","id":"native-fixture","args":{"ServerName":"tools","ToolName":"note","Arguments":{"priority":1}}}`), sig))
	_ = raw.Set("type", antigravityAGYAggregateCall)
	index := newAntigravityReplayRequestIndex(original.Bytes())
	_ = raw.Set("contextHash", index.contextFingerprint(1))
	_ = raw.Set("agyLayoutAnchor", antigravityAGYReplayLayoutAnchors(index, 1)[0])
	ctx := context.WithValue(internalcache.WithSignatureCacheScope(context.Background(), "fixture-owner"), antigravityAGYAggregateReplayKey{}, "tools")
	internalcache.ClearAntigravityCredentialSignatures()
	internalcache.RecordAntigravityCredentialSignatureContext(ctx, "fixture-owner", sig)
	t.Cleanup(internalcache.ClearAntigravityCredentialSignatures)
	for _, tt := range []struct {
		name    string
		edit    func(*ojson.Doc)
		unowned bool
		allow   bool
	}{
		{name: "exact pair", allow: true},
		{name: "evicted ownership", unowned: true},
		{name: "changed args", edit: func(d *ojson.Doc) { _ = d.Set(callPath+".args.priority", 2) }},
		{name: "changed call ID", edit: func(d *ojson.Doc) { _ = d.Set(callPath+".id", "other-call") }},
		{name: "wrong result ID", edit: func(d *ojson.Doc) { _ = d.Set(resultPath+".id", "other-call") }},
		{name: "wrong result name", edit: func(d *ojson.Doc) { _ = d.Set(resultPath+".name", "other-tool") }},
		{name: "changed prefix", edit: func(d *ojson.Doc) { _ = d.Set("request.contents.0.parts.0.text", "changed") }},
		{name: "changed visible layout within the same turn", edit: func(d *ojson.Doc) {
			_ = d.SetRaw("request.contents.1.parts.1", d.Get("request.contents.1.parts.0").Raw)
			_ = d.SetRaw("request.contents.1.parts.0", `{"text":"inserted before the matched call"}`)
		}},
		{name: "second result", edit: func(d *ojson.Doc) {
			_ = d.SetRaw("request.contents.2.parts.1", d.Get("request.contents.2.parts.0").Raw)
		}},
		{name: "second call", edit: func(d *ojson.Doc) {
			_ = d.SetRaw("request.contents.1.parts.1", d.Get("request.contents.1.parts.0").Raw)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			doc := ojson.NewDoc(original.Bytes())
			if tt.edit != nil {
				tt.edit(doc)
			}
			want := ojson.NewDoc(doc.Bytes())
			if tt.unowned {
				internalcache.ClearAntigravityCredentialSignatures()
				defer internalcache.RecordAntigravityCredentialSignatureContext(ctx, "fixture-owner", sig)
			}
			kept, _ := applyAntigravityAGYAggregateReplay(ctx, doc, [][]byte{raw.Bytes()})
			if (len(kept) == 1) != tt.allow || strings.Contains(doc.String(), sig) != tt.allow {
				t.Fatalf("restored=%t, want %t", len(kept) == 1, tt.allow)
			}
			if tt.allow {
				_ = want.Set(callPath+".id", id)
				_ = want.Set(resultPath+".id", id)
			}
			if doc.Get(callPath).Raw != want.Get(callPath).Raw || doc.Get(resultPath).Raw != want.Get(resultPath).Raw {
				t.Fatal("opaque replay changed the call/result beyond authorized native-ID correlation")
			}
		})
	}
}

func TestAGYScopedReplayRejectsReorderedParallelCalls(t *testing.T) {
	const sig = "fixture-parallel-leading-opaque-marker"
	const owner = "fixture-parallel-leading-owner"
	ctx := context.WithValue(internalcache.WithSignatureCacheScope(t.Context(), owner), antigravityAGYAggregateReplayKey{}, "tools")
	internalcache.ClearAntigravityCredentialSignatures()
	t.Cleanup(internalcache.ClearAntigravityCredentialSignatures)
	internalcache.RecordAntigravityCredentialSignatureContext(ctx, owner, sig)
	doc := ojson.NewDocString(`{"request":{"tools":[{"functionDeclarations":[{"name":"note"}]}],"contents":[{"role":"user","parts":[{"text":"first"}]},{"role":"model","parts":[]},{"role":"user","parts":[]}]}}`)
	nativeIDs := []string{"native-first", "native-sibling"}
	const args = `{}`
	var rawCalls [][]byte
	var layout antigravityAGYReplayLayout
	for i, id := range nativeIDs {
		stable := util.GeminiClaudeToolUseID(id, "note", args)
		call := ojson.Parse(fmt.Sprintf(`{"name":"call_mcp_tool","id":%q,"args":{"ServerName":"tools","ToolName":"note"}}`, id))
		marker := ""
		if i == 0 {
			marker = sig
		}
		item := ojson.NewDoc(buildAntigravityFunctionCallPartItem(1, i, 0, call, marker))
		if err := item.Set("type", antigravityAGYAggregateCall); err != nil {
			t.Fatal(err)
		}
		_ = item.Set("contextHash", newAntigravityReplayRequestIndex(doc.Bytes()).contextFingerprint(1))
		_ = item.Set("agyLayoutAnchor", layout.call(call))
		rawCalls = append(rawCalls, item.Bytes())
		_ = doc.SetRaw(fmt.Sprintf("request.contents.1.parts.%d", i), fmt.Sprintf(`{"functionCall":{"name":"note","id":%q,"args":{}}}`, stable))
		_ = doc.SetRaw(fmt.Sprintf("request.contents.2.parts.%d", i), fmt.Sprintf(`{"functionResponse":{"name":"note","id":%q,"response":{"result":"fixture"}}}`, stable))
	}
	const first, second = "request.contents.1.parts.0", "request.contents.1.parts.1"
	positive := ojson.NewDoc(doc.Bytes())
	if retained, _ := applyAntigravityAGYAggregateReplay(ctx, positive, rawCalls); len(retained) != 2 ||
		positive.Get(first+".thoughtSignature").String() != sig || positive.Get(second+".thoughtSignature").Exists() {
		t.Fatal("unaltered layout must recover both calls without signing the sibling")
	}
	a, b := doc.Get(first).Raw, doc.Get(second).Raw
	_ = doc.SetRaw(first, b)
	_ = doc.SetRaw(second, a)
	before := doc.String()
	if retained, _ := applyAntigravityAGYAggregateReplay(ctx, doc, rawCalls); len(retained) != 0 || doc.String() != before {
		t.Fatal("reordered calls must not restore either native ID or the signature")
	}
}

func TestAGYScopedReplayDetachedMarkerStaysInCurrentCallGroup(t *testing.T) {
	const marker = "fixture-detached-marker"
	item := func(content, part int, signature string) []byte {
		return []byte(fmt.Sprintf(`{"type":%q,"contentIndex":%d,"partIndex":%d,"thoughtSignature":%q}`, antigravityAGYAggregateCall, content, part, signature))
	}
	for _, tc := range []struct {
		name       string
		current    [][]byte
		wantAttach bool
	}{
		{name: "leading unsigned", current: [][]byte{item(3, 0, ""), item(3, 1, "")}, wantAttach: true},
		{name: "already signed leading call", current: [][]byte{item(3, 0, "existing-marker"), item(3, 1, "")}},
		{name: "missing leading call", current: [][]byte{item(3, 1, "")}},
		{name: "no current call"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			older := item(1, 1, "")
			items := append([][]byte{older}, tc.current...)
			a := &antigravityReasoningReplayAccumulator{items: items, contentIndex: 3, agyProjectedCalls: true}
			a.agyCallGroup.add(0)
			a.agyCallGroup.add(1)
			if attached := a.attachDetachedSignatureToLastFunctionCall(marker, 2); attached != tc.wantAttach {
				t.Fatalf("attached=%t, want %t", attached, tc.wantAttach)
			}
			for i, row := range a.items {
				if found := ojson.GetBytes(row, "thoughtSignature").String() == marker; found != (i == 1 && tc.wantAttach) {
					t.Fatalf("unexpected detached marker association at item %d", i)
				}
			}
		})
	}
}

func TestTwoTurnOfflineAggregate(t *testing.T) {
	// The ownership registry outlives a replay cache reset. Never give two
	// synthetic credentials the same supposedly provider-owned marker.
	internalcache.ClearAntigravityCredentialSignatures()
	t.Cleanup(internalcache.ClearAntigravityCredentialSignatures)
	for _, profile := range []string{"off", "agy"} {
		t.Run(profile, func(t *testing.T) {
			internalcache.ClearAntigravityReasoningReplayCache()
			t.Cleanup(internalcache.ClearAntigravityReasoningReplayCache)
			const model = "gemini-3-pro"
			const marker = "early-fixture-marker-7182"
			const result = "fixture-result-4713"
			const callID = "call_fixture_4713"
			// Distinct marker bytes for the two independent fixture owners.
			sig := strings.Repeat("p", 128)
			if profile == "agy" {
				sig = strings.Repeat("q", 128)
			}
			const request = `{"model":"gemini-3-pro","max_tokens":512,"stream":false,"tools":[{"name":"note","description":"Emit a fixed test result","input_schema":{"type":"object","properties":{"priority":{"type":"integer"}},"required":["priority"]}}],"messages":[{"role":"user","content":"early-fixture-marker-7182"}]}`
			actualTool := `{"id":"` + callID + `","name":"note","args":{"priority":1}}`
			if profile == "agy" {
				actualTool = `{"id":"` + callID + `","name":"call_mcp_tool","args":{"ServerName":"tools","ToolName":"note","Arguments":{"priority":1}}}`
			}
			callSSE := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"thoughtSignature":"` + sig + `","functionCall":` + actualTool + `}]}}],"modelVersion":"gemini-3-pro","responseId":"fixture-first"}}` + "\n\n"
			textSSE := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"fixture turn complete"}]},"finishReason":"STOP"}],"modelVersion":"gemini-3-pro","responseId":"fixture-second"}}` + "\n\n"
			file := filepath.Join(t.TempDir(), "dispatch-ledger")
			// CPA is a forwarding proxy; this harmless caller-side handler is fixture code,
			// not a claim to exercise an external application's tool dispatcher.
			dispatch := func(resp []byte) []ojson.Result {
				var calls []ojson.Result
				for _, block := range ojson.GetBytes(resp, "content").Array() {
					if block.Get("type").String() != "tool_use" {
						continue
					}
					calls = append(calls, block)
					if block.Get("name").String() != "note" || block.Get("input.priority").Type != ojson.Number || block.Get("input.priority").Int() != 1 {
						t.Errorf("unexpected caller-visible tool (not executed): %s", block.Raw)
						continue
					}
					f, err := os.OpenFile(file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
					if err != nil {
						t.Fatal(err)
					}
					_, writeErr := fmt.Fprintln(f, block.Get("id").String())
					syncErr := f.Sync()
					closeErr := f.Close()
					if writeErr != nil || syncErr != nil || closeErr != nil {
						t.Fatalf("fixture tool ledger write/sync/close: %v / %v / %v", writeErr, syncErr, closeErr)
					}
				}
				return calls
			}
			cfg := &config.Config{}
			if profile == "agy" {
				cfg.Antigravity.ContentProfile = "agy"
			}
			exec := NewAntigravityExecutor(cfg)
			ctx, cancel := context.WithTimeout(cliproxyauth.WithSkipPersist(context.Background()), 25*time.Second)
			defer cancel()
			const conversation = "fixture-two-turn-shared-conversation"
			turn := func(phase, account, sessionID, payload, sse string) (wire, reply []byte) {
				auth := newIssue7881TestAuth(t.Name() + "-" + account)
				auth.Status = cliproxyauth.StatusActive
				transportCalls := 0
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					transportCalls++
					if req.Method != http.MethodPost || !strings.HasSuffix(req.URL.Path, ":streamGenerateContent") || transportCalls != 1 {
						return nil, fmt.Errorf("unexpected local transport request %s %s count=%d", req.Method, req.URL.Path, transportCalls)
					}
					var err error
					wire, err = io.ReadAll(req.Body)
					if err != nil {
						return nil, err
					}
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sse))}, nil
				})
				manager := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
				manager.RegisterExecutor(exec)
				manager.SetRoundTripperProvider(issue7751StaticRTProvider{rt: rt})
				if _, err := manager.Register(ctx, auth); err != nil {
					t.Fatalf("%s register: %v", phase, err)
				}
				registry.GetGlobalRegistry().RegisterClient(auth.ID, "antigravity", []*registry.ModelInfo{{ID: model}})
				defer registry.GetGlobalRegistry().UnregisterClient(auth.ID)
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, ResponseFormat: sdktranslator.FormatClaude, Headers: http.Header{"Session-Id": {sessionID}}}
				response, err := manager.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{Model: model, Payload: []byte(payload)}, opts)
				if err != nil || transportCalls != 1 || len(wire) == 0 {
					t.Fatalf("%s controller aggregate not exercised: %v transport_calls=%d", phase, err, transportCalls)
				}
				return wire, response.Payload
			}
			wire1, first := turn("phase1", "owner", conversation, request, callSSE)
			originScope := antigravitySignatureOwnershipScope(newIssue7881TestAuth(t.Name() + "-owner"))
			foreignScope := antigravitySignatureOwnershipScope(newIssue7881TestAuth(t.Name() + "-other-owner"))
			originalOwned := internalcache.HasAntigravityCredentialSignatureContext(ctx, originScope, sig)
			foreignOwned := internalcache.HasAntigravityCredentialSignatureContext(ctx, foreignScope, sig)
			t.Logf("phase1_owner_recorded=%t foreign_owner_recorded=%t", originalOwned, foreignOwned)
			if !originalOwned || foreignOwned {
				t.Fatal("the synthetic response must establish ownership only for its origin credential")
			}
			wrapped := strings.Contains(string(wire1), `"call_mcp_tool"`)
			t.Logf("phase1_aggregate=true profile_declaration_wrapped=%t", wrapped)
			if wrapped != (profile == "agy") {
				t.Fatalf("profile not exercised as intended")
			}
			calls := dispatch(first)
			if len(calls) != 1 || calls[0].Get("id").String() == "" || calls[0].Get("name").String() != "note" {
				t.Fatalf("need one caller-visible note call, got %s", first)
			}
			id := calls[0].Get("id").String()
			doc := ojson.NewDocString(request)
			_ = doc.SetRaw("messages.1", `{"role":"assistant","content":[`+calls[0].Raw+`]}`)
			_ = doc.Set("messages.2", map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": result}}})
			next := doc.String()
			if ojson.Get(next, "messages.1.content.0").Raw != calls[0].Raw || ojson.Get(next, "messages.2.content.0.tool_use_id").String() != id {
				t.Fatal("fixture did not preserve caller's call and bound result exactly")
			}
			foreignWire, foreign := turn("phase2-foreign-control", "other-owner", conversation, next, textSSE)
			otherSessionWire, otherSession := turn("phase2-other-session-control", "owner", "fixture-unrelated-conversation", next, textSSE)
			wire2, second := turn("phase2-same-owner", "owner", conversation, next, textSSE)
			internalcache.ClearAntigravityCredentialSignatures()
			evictedWire, evicted := turn("phase2-evicted-lease-control", "owner", conversation, next, textSSE)
			if profile == "agy" {
				for i, rejectedWire := range [][]byte{foreignWire, otherSessionWire, evictedWire} {
					for _, row := range ojson.GetBytes(rejectedWire, "request.contents").Array() {
						for _, part := range row.Get("parts").Array() {
							if part.Get("functionCall.id").String() == callID || part.Get("functionResponse.id").String() == callID || part.Get("thoughtSignature").String() == sig {
								t.Fatalf("denied control %d restored native correlation or opaque marker", i)
							}
						}
					}
				}
			}
			extra := len(dispatch(second)) + len(dispatch(foreign)) + len(dispatch(otherSession)) + len(dispatch(evicted))
			ledger, ledgerErr := os.ReadFile(file)
			executions := len(strings.Fields(string(ledger)))
			wireText := string(wire2)
			contents := ojson.GetBytes(wire2, "request.contents").Array()
			markerAt, callAt, resultAt := -1, -1, -1
			matchingCallSig := false
			markerUses, callUses, resultUses := 0, 0, 0
			markerRole := "absent"
			markerWrapped := false
			for i, content := range contents {
				for j, part := range content.Get("parts").Array() {
					text := part.Get("text").String()
					normalized := text
					wrappedPart := strings.HasPrefix(text, "<USER_REQUEST>\n") && strings.HasSuffix(text, "\n</USER_REQUEST>")
					if wrappedPart {
						normalized = strings.TrimSuffix(strings.TrimPrefix(text, "<USER_REQUEST>\n"), "\n</USER_REQUEST>")
					}
					occurrences := strings.Count(normalized, marker)
					if occurrences > 0 {
						markerUses += occurrences
						if normalized == marker {
							markerAt = i
							markerRole = content.Get("role").String()
							markerWrapped = wrappedPart
						}
					}
					fc := part.Get("functionCall")
					if fc.Get("name").String() == "note" || fc.Get("args.ToolName").String() == "note" {
						callAt = i
						callUses++
						matchingCallSig = part.Get("thoughtSignature").String() == sig
					}
					if fr := part.Get("functionResponse"); fr.Exists() && strings.Contains(fr.Raw, result) {
						resultAt = i
						resultUses++
					}
					t.Logf("wire_part profile=%s content_index=%d part_index=%d role=%s first_user_exact=%t first_user_occurrences=%d known_wrapper=%t bound_call=%t bound_result=%t opaque=%t", profile, i, j, content.Get("role").String(), normalized == marker, occurrences, wrappedPart, callAt == i && fc.Exists(), resultAt == i && part.Get("functionResponse").Exists(), part.Get("thoughtSignature").String() == sig)
				}
			}
			ordered := markerAt >= 0 && markerAt < callAt && callAt < resultAt
			crossed := strings.Contains(string(foreignWire), sig)
			crossedSession := strings.Contains(string(otherSessionWire), sig)
			t.Logf("wire_impact profile=%s first_user_occurrences=%d first_user_role=%s first_user_wrapped_exactly=%t first_user_index=%d call_occurrences=%d call_index=%d result_occurrences=%d result_index=%d semantic_order=%t opaque_present=%t", profile, markerUses, markerRole, markerWrapped, markerAt, callUses, callAt, resultUses, resultAt, ordered, strings.Contains(wireText, sig))
			t.Logf("two_turn profile=%s phase1_calls=%d phase2_extra_calls=%d fixture_tool_executions=%d early_marker_call_result_order=%t same_owner_call_opaque_replay=%t same_owner_opaque_anywhere=%t foreign_owner_cached_opaque_replayed=%t other_session_cached_opaque_replayed=%t caller_dispatcher=fixture-only", profile, len(calls), extra, executions, ordered, matchingCallSig, strings.Contains(wireText, sig), crossed, crossedSession)
			if ledgerErr != nil || string(ledger) != id+"\n" || extra != 0 || crossed || crossedSession || !ordered || markerUses != 1 || markerRole != "user" || markerWrapped != (profile == "agy") || callUses != 1 || resultUses != 1 || !matchingCallSig {
				t.Errorf("continuity criteria failed (ledger readable %t, ordered indices %d/%d/%d)", ledgerErr == nil, markerAt, callAt, resultAt)
			}
		})
	}
}

func TestAGYAggregateReplayFixpointSeesRestoredOrdinaryPrefix(t *testing.T) {
	internalcache.ClearAntigravityCredentialSignatures()
	t.Cleanup(internalcache.ClearAntigravityCredentialSignatures)
	const ordinarySig = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const mcpSig = "mmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmmm"
	const ordinaryArgs = `{"priority":1}`
	const mcpArgs = `{"priority":2}`
	ordinaryCaller := util.GeminiClaudeToolUseID("ordinary-native", "note", ordinaryArgs)
	mcpCaller := util.GeminiClaudeToolUseID("mcp-native", "note", mcpArgs)
	doc := ojson.NewDocString(`{"request":{"tools":[{"functionDeclarations":[{"name":"note"}]}],"contents":[{"role":"user","parts":[{"text":"first"}]},{"role":"model","parts":[{"functionCall":{"id":"` + ordinaryCaller + `","name":"note","args":` + ordinaryArgs + `}}]},{"role":"user","parts":[{"functionResponse":{"id":"` + ordinaryCaller + `","name":"note","response":{"result":"ok"}}}]},{"role":"model","parts":[{"functionCall":{"id":"` + mcpCaller + `","name":"note","args":` + mcpArgs + `}}]},{"role":"user","parts":[{"functionResponse":{"id":"` + mcpCaller + `","name":"note","response":{"result":"ok"}}}]}]}}`)
	ordinary := buildAntigravityFunctionCallPartItem(1, 0, 0, ojson.Parse(`{"id":"ordinary-native","name":"note","args":`+ordinaryArgs+`}`), ordinarySig)
	afterOrdinary := ojson.NewDoc(doc.Bytes())
	updated, changed := applyAntigravityReasoningReplayItemsWithOptions(afterOrdinary.Bytes(), [][]byte{ordinary}, nil, false)
	if !changed || !strings.Contains(string(updated), `"id":"ordinary-native"`) {
		t.Fatalf("ordinary replay did not restore its native ID: %s", updated)
	}
	_ = afterOrdinary.SetRawBytes("request.contents", []byte(ojson.GetBytes(updated, "request.contents").Raw))
	index := newAntigravityReplayRequestIndexFromFields(afterOrdinary.Get, nil, false)
	mcp := ojson.NewDoc(buildAntigravityFunctionCallPartItem(3, 0, 0, ojson.Parse(`{"id":"mcp-native","name":"call_mcp_tool","args":{"ServerName":"tools","ToolName":"note","Arguments":`+mcpArgs+`}}`), mcpSig))
	_ = mcp.Set("type", antigravityAGYAggregateCall)
	_ = mcp.Set("contextHash", index.contextFingerprint(3))
	_ = mcp.Set("agyLayoutAnchor", antigravityAGYReplayLayoutAnchors(index, 3)[0])
	ctx := context.WithValue(internalcache.WithSignatureCacheScope(context.Background(), "mixed-owner"), antigravityAGYAggregateReplayKey{}, "tools")
	internalcache.RecordAntigravityCredentialSignatureContext(ctx, "mixed-owner", ordinarySig)
	internalcache.RecordAntigravityCredentialSignatureContext(ctx, "mixed-owner", mcpSig)
	retained, changed := applyAntigravityAGYReplayPassesDoc(ctx, doc, [][]byte{ordinary, mcp.Bytes()}, nil, false)
	if len(retained) != 1 || !changed || !strings.Contains(doc.String(), `"id":"ordinary-native"`) || !strings.Contains(doc.String(), `"id":"mcp-native"`) || !strings.Contains(doc.String(), mcpSig) {
		t.Fatalf("fixpoint did not restore the mixed prefix/call: retained=%d changed=%t %s", len(retained), changed, doc.String())
	}
}

// A native built-in later in the same turn keeps its detached signature. Only
// the projected group the carrier directly follows suppresses the ordinary
// fallback; an earlier MCP group separated from the carrier must not.
func TestAGYScopedReplayDetachedMarkerReachesNativeAfterEarlierMCPGroup(t *testing.T) {
	const marker = "fixture-detached-native-marker"
	mcp := []byte(fmt.Sprintf(`{"type":%q,"contentIndex":3,"partIndex":0,"thoughtSignature":"mcp-owned-marker"}`, antigravityAGYAggregateCall))
	// A native built-in is an ordinary function_call_part; the group no longer
	// reaches the carrier because the built-in sits between them.
	native := buildAntigravityFunctionCallPartItem(3, 1, 0, ojson.Parse(`{"name":"manage_task","args":{"Action":"list"}}`), "")
	a := &antigravityReasoningReplayAccumulator{items: [][]byte{mcp, native}, contentIndex: 3, agyProjectedCalls: true}
	a.agyCallGroup.add(0)
	const carrierPartIndex = 2
	if attached := a.attachDetachedSignatureToLastFunctionCall(marker, carrierPartIndex); !attached {
		t.Fatal("a native built-in after an earlier MCP group lost its detached signature")
	}
	if got := ojson.GetBytes(a.items[0], "thoughtSignature").String(); got != "mcp-owned-marker" {
		t.Fatalf("the earlier MCP group's signature was changed to %q", got)
	}
	if got := ojson.GetBytes(a.items[1], "thoughtSignature").String(); got != marker {
		t.Fatalf("native built-in signature = %q, want the detached marker", got)
	}
}

// When the strict matcher declines the projected group the carrier directly
// follows, the fallback must not move the marker onto that group or onto an
// older call. Here the adjacent group's leading call is already signed, so the
// strict matcher returns false and the marker stays unassigned.
func TestAGYScopedReplayDetachedMarkerStaysUnassignedAfterAdjacentProjectGroup(t *testing.T) {
	const marker = "fixture-detached-unassigned"
	item := func(part int, signature string) []byte {
		return []byte(fmt.Sprintf(`{"type":%q,"contentIndex":3,"partIndex":%d,"thoughtSignature":%q}`, antigravityAGYAggregateCall, part, signature))
	}
	older := item(0, "older-owned-marker")
	leading := item(1, "already-signed-marker")
	trailing := item(2, "")
	a := &antigravityReasoningReplayAccumulator{items: [][]byte{older, leading, trailing}, contentIndex: 3, agyProjectedCalls: true}
	a.agyCallGroup.add(1)
	a.agyCallGroup.add(2)
	if attached := a.attachDetachedSignatureToLastFunctionCall(marker, 3); attached {
		t.Fatal("a detached marker after a declined projected group was attached")
	}
	for i, row := range a.items {
		if ojson.GetBytes(row, "thoughtSignature").String() == marker {
			t.Fatalf("detached marker leaked onto item %d", i)
		}
	}
}

// A parameterless Claude tool is advertised upstream with a synthetic
// "reason" parameter. The response translator strips it from the arguments
// the caller sees, so the next turn carries {} while the strict ledger holds
// the raw Arguments. The strict match has to apply the same schema-normalized
// projection the translator used, or it rejects an unchanged follow-up and
// loses the native ID and the cached signature. The restored pair still
// carries the original signed wrapper arguments.
func TestAGYAggregateReplayMatchesSchemaCleanedToolArguments(t *testing.T) {
	internalcache.ClearAntigravityCredentialSignatures()
	t.Cleanup(internalcache.ClearAntigravityCredentialSignatures)
	const id = "native-reason"
	const name = "ping"
	sig := strings.Repeat("r", 128)
	rawArgs := `{"reason":"call the tool"}`
	stable := util.GeminiClaudeToolUseID(id, name, rawArgs)
	const callPath = "request.contents.1.parts.0.functionCall"
	const resultPath = "request.contents.2.parts.0.functionResponse"
	// The caller sends the cleaned arguments ({}); its tool id was derived
	// from the raw wrapper arguments the model produced.
	doc := ojson.NewDocString(`{"request":{"tools":[{"functionDeclarations":[{"name":"ping"}]}],"contents":[{"role":"user","parts":[{"text":"first"}]},{"role":"model","parts":[{"functionCall":{"name":"ping","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"name":"ping","response":{"result":"pong"}}}]}]}}`)
	_ = doc.Set(callPath+".id", stable)
	_ = doc.Set(resultPath+".id", stable)
	raw := ojson.NewDoc(buildAntigravityFunctionCallPartItem(1, 0, 0, ojson.Parse(`{"name":"call_mcp_tool","id":"native-reason","args":{"ServerName":"tools","ToolName":"ping","Arguments":{"reason":"call the tool"}}}`), sig))
	_ = raw.Set("type", antigravityAGYAggregateCall)
	index := newAntigravityReplayRequestIndex(doc.Bytes())
	_ = raw.Set("contextHash", index.contextFingerprint(1))
	_ = raw.Set("agyLayoutAnchor", antigravityAGYReplayLayoutAnchors(index, 1)[0])
	ctx := context.WithValue(internalcache.WithSignatureCacheScope(context.Background(), "reason-owner"), antigravityAGYAggregateReplayKey{}, "tools")
	internalcache.RecordAntigravityCredentialSignatureContext(ctx, "reason-owner", sig)

	// Claude request: the original declares no parameters, so the placeholder
	// is synthetic; the translated schema carries it.
	original := []byte(`{"tools":[{"name":"ping","description":"Ping.","input_schema":{"type":"object","properties":{},"additionalProperties":false}}],"messages":[{"role":"user","content":"first"}]}`)
	translated := []byte(`{"tools":[{"functionDeclarations":[{"name":"ping","description":"Ping.","parameters":{"type":"OBJECT","properties":{"reason":{"type":"STRING","description":"reason"}},"required":["reason"]}}]}]}`)
	schemas := antigravityAGYReplaySchemas{originalRequest: original, translatedRequest: translated}

	kept, _ := applyAntigravityAGYAggregateReplayWithSchemas(ctx, doc, [][]byte{raw.Bytes()}, schemas)
	if len(kept) != 1 {
		t.Fatalf("the schema-cleaned follow-up was rejected: retained=%d doc=%s", len(kept), doc.String())
	}
	if got := doc.Get(callPath + ".id").String(); got != id {
		t.Fatalf("native call id = %q, want %q", got, id)
	}
	// The signature sits on the model part that carries the call.
	if got := doc.Get("request.contents.1.parts.0.thoughtSignature").String(); got != sig {
		t.Fatalf("restored signature = %q, want the original", got)
	}
	if got := doc.Get(callPath + ".args").String(); got != rawArgs {
		t.Fatalf("restored wrapper arguments = %s, want the original signed wrapper %s", got, rawArgs)
	}
}

// An ordinary follow-up whose arguments differ from the ledger only in key
// order or spacing is matched, and the caller's exact argument bytes are kept.
// Rewriting them would change the request from one turn to the next for no
// reason and disturb the upstream prefix cache. Only the native ID and the
// signature are restored.
func TestAGYAggregateReplayKeepsCallerArgumentBytesWhenSemanticallyEqual(t *testing.T) {
	internalcache.ClearAntigravityCredentialSignatures()
	t.Cleanup(internalcache.ClearAntigravityCredentialSignatures)
	const id = "native-order"
	const name = "note"
	sig := strings.Repeat("o", 128)
	const callPath = "request.contents.1.parts.0.functionCall"
	const resultPath = "request.contents.2.parts.0.functionResponse"
	for _, tc := range []struct{ name, ledger, caller string }{
		{name: "key order differs", ledger: `{"priority":1,"tag":"x"}`, caller: `{"tag":"x","priority":1}`},
		{name: "spacing differs", ledger: `{"priority":1}`, caller: `{ "priority" : 1 }`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stable := util.GeminiClaudeToolUseID(id, name, tc.ledger)
			doc := ojson.NewDocString(`{"request":{"tools":[{"functionDeclarations":[{"name":"note"}]}],"contents":[{"role":"user","parts":[{"text":"first"}]},{"role":"model","parts":[{"functionCall":{"name":"note","args":` + tc.caller + `}}]},{"role":"user","parts":[{"functionResponse":{"name":"note","response":{"result":"ok"}}}]}]}}`)
			_ = doc.Set(callPath+".id", stable)
			_ = doc.Set(resultPath+".id", stable)
			raw := ojson.NewDoc(buildAntigravityFunctionCallPartItem(1, 0, 0, ojson.Parse(`{"name":"call_mcp_tool","id":"native-order","args":{"ServerName":"tools","ToolName":"note","Arguments":`+tc.ledger+`}}`), sig))
			_ = raw.Set("type", antigravityAGYAggregateCall)
			index := newAntigravityReplayRequestIndex(doc.Bytes())
			_ = raw.Set("contextHash", index.contextFingerprint(1))
			_ = raw.Set("agyLayoutAnchor", antigravityAGYReplayLayoutAnchors(index, 1)[0])
			ctx := context.WithValue(internalcache.WithSignatureCacheScope(context.Background(), "order-owner"), antigravityAGYAggregateReplayKey{}, "tools")
			internalcache.RecordAntigravityCredentialSignatureContext(ctx, "order-owner", sig)
			kept, _ := applyAntigravityAGYAggregateReplay(ctx, doc, [][]byte{raw.Bytes()})
			if len(kept) != 1 {
				t.Fatalf("a semantically identical follow-up was rejected: %s", doc.String())
			}
			if got := doc.Get(callPath + ".args").Raw; got != tc.caller {
				t.Fatalf("the caller's argument bytes were rewritten: got %s, want %s", got, tc.caller)
			}
			if got := doc.Get(callPath + ".id").String(); got != id {
				t.Fatalf("native call id = %q, want %q", got, id)
			}
			if got := doc.Get("request.contents.1.parts.0.thoughtSignature").String(); got != sig {
				t.Fatalf("signature was not restored")
			}
		})
	}
}

// The layout anchor on the match side is computed from the caller's history,
// which is already projected: a downstream tool that is itself named
// call_mcp_tool must be taken as the caller's own tool and not projected a
// second time. Projecting again declares the layout invalid when the tool's
// own arguments have no capitalized ToolName, and otherwise folds the router
// onto the inner tool, so an unchanged follow-up is rejected. Both argument
// shapes are covered, each followed by a second call in the same turn whose
// anchor must not be disturbed.
func TestAGYAggregateReplayMatchesDownstreamToolNamedCallMCPTool(t *testing.T) {
	for _, tc := range []struct{ name, routerArgs string }{
		{name: "router arguments ToolName and Arguments", routerArgs: `{"ToolName":"read","Arguments":{"path":"notes.txt"}}`},
		{name: "router arguments without capitalized ToolName", routerArgs: `{"tool":"read","input":{"path":"notes.txt"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			internalcache.ClearAntigravityCredentialSignatures()
			t.Cleanup(internalcache.ClearAntigravityCredentialSignatures)
			const id = "native-router"
			sig := strings.Repeat("m", 128)
			routerArgs := tc.routerArgs
			stable := util.GeminiClaudeToolUseID(id, "call_mcp_tool", routerArgs)
			const callPath = "request.contents.1.parts.0.functionCall"
			const resultPath = "request.contents.2.parts.0.functionResponse"
			doc := ojson.NewDocString(`{"request":{"tools":[{"functionDeclarations":[{"name":"call_mcp_tool"},{"name":"note"}]}],"contents":[{"role":"user","parts":[{"text":"first"}]},{"role":"model","parts":[{"functionCall":{"name":"call_mcp_tool","args":` + routerArgs + `}},{"functionCall":{"id":"later","name":"note","args":{"priority":1}}}]},{"role":"user","parts":[{"functionResponse":{"name":"call_mcp_tool","response":{"result":"ok"}}},{"functionResponse":{"id":"later","name":"note","response":{"result":"ok"}}}]}]}}`)
			_ = doc.Set(callPath+".id", stable)
			_ = doc.Set(resultPath+".id", stable)
			upstream := `{"name":"call_mcp_tool","id":"native-router","args":{"ServerName":"tools","ToolName":"call_mcp_tool","Arguments":` + routerArgs + `}}`
			raw := ojson.NewDoc(buildAntigravityFunctionCallPartItem(1, 0, 0, ojson.Parse(upstream), sig))
			_ = raw.Set("type", antigravityAGYAggregateCall)
			index := newAntigravityReplayRequestIndex(doc.Bytes())
			_ = raw.Set("contextHash", index.contextFingerprint(1))
			_ = raw.Set("agyLayoutAnchor", antigravityAGYRecordedLayoutAnchor(ojson.Parse(upstream)))
			ctx := context.WithValue(internalcache.WithSignatureCacheScope(context.Background(), "router-owner"), antigravityAGYAggregateReplayKey{}, "tools")
			internalcache.RecordAntigravityCredentialSignatureContext(ctx, "router-owner", sig)

			kept, _ := applyAntigravityAGYAggregateReplay(ctx, doc, [][]byte{raw.Bytes()})
			if len(kept) != 1 {
				t.Fatalf("an unchanged follow-up through a downstream tool named call_mcp_tool was rejected: %s", doc.String())
			}
			if got := doc.Get(callPath + ".id").String(); got != id {
				t.Fatalf("native call id = %q, want %q", got, id)
			}
			if got := doc.Get("request.contents.1.parts.0.thoughtSignature").String(); got != sig {
				t.Fatalf("the cached signature was not restored")
			}
			// The later call in the same turn is untouched.
			if got := doc.Get("request.contents.1.parts.1.functionCall.id").String(); got != "later" {
				t.Fatalf("the later call in the turn was disturbed: id = %q", got)
			}
			if doc.Get("request.contents.1.parts.1.thoughtSignature").Exists() {
				t.Fatalf("the later call received a signature it does not own: %s", doc.String())
			}
		})
	}
}
