package helps

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type copilotTestKV struct {
	kvstore.KVClient
	writes      []string
	unavailable bool
}

func (s *copilotTestKV) KVGet(ctx context.Context, key string) ([]byte, bool, error) {
	if s.unavailable {
		return nil, false, errors.New("fixture KV is unavailable")
	}
	return s.KVClient.KVGet(ctx, key)
}

func (s *copilotTestKV) KVSet(ctx context.Context, key string, value []byte, opts kvstore.KVSetOptions) (bool, error) {
	if s.unavailable {
		return false, errors.New("fixture KV is unavailable")
	}
	s.writes = append(s.writes, key)
	if opts.PX <= 0 {
		return false, errors.New("missing Fusion TTL")
	}
	return s.KVClient.KVSet(ctx, key, value, opts)
}

func (s *copilotTestKV) KVCompareAndSwap(ctx context.Context, key string, expected []byte, exists bool, value []byte, ttl time.Duration) (bool, error) {
	s.writes = append(s.writes, key)
	if ttl <= 0 {
		return false, errors.New("missing Fusion TTL")
	}
	return s.KVClient.KVCompareAndSwap(ctx, key, expected, exists, value, ttl)
}

func newCopilotTestKV(t *testing.T) *copilotTestKV {
	t.Helper()
	bolt, errOpen := kvstore.OpenBoltStore(filepath.Join(t.TempDir(), "copilot.db"))
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	t.Cleanup(func() {
		if errClose := bolt.Close(); errClose != nil {
			t.Error(errClose)
		}
	})
	backend := &copilotTestKV{KVClient: bolt}
	previous := kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) { return backend, true, nil })
	t.Cleanup(func() { kvstore.RegisterHomeProvider(previous) })
	return backend
}

func TestCopilotSharedContinuationBindings(t *testing.T) {
	ctx := t.Context()
	backend := newCopilotTestKV(t)
	now := time.Now()
	clock := func() time.Time { return now }
	store := &copilotAutoStore{now: clock}
	const model, alias = copilot.FusionMaxModel, "max-alias"
	const caller, session, grant = "caller-a", "synthetic-session", "private-fusion-grant"
	ownerScope := copilotOwnerScope(caller, session, copilot.HydraFusionMax)
	source := translator.FormatOpenAIResponse
	writer := NewCopilotAutoRouter(NewCopilotTurnLinks())
	reader := NewCopilotAutoRouter(NewCopilotTurnLinks())
	makePlan := func(owner, credential, prompt string) *CopilotAutoPlan {
		scope := uuid.NewSHA1(ownerScope, []byte(credential))
		payload := []byte(fmt.Sprintf(`{"input":[{"role":"user","content":%q}]}`, prompt))
		history := ParseCopilotTurnInput(payload, source, copilotAutoSelection).history
		draft, _ := (copilot.Model{ID: "draft-model", Endpoints: []string{copilot.Chat}}).AutoRoute(nil)
		final, _ := (copilot.Model{ID: "repair-model", Endpoints: []string{copilot.Responses}}).AutoRoute(nil)
		selection := &copilot.AutoSelection{
			ExpiresAt: now.Add(time.Minute), SessionToken: grant,
			Plan: &copilot.FusionPlan{Pattern: "cascade", Steps: []copilot.FusionStep{{Role: "draft", Route: draft}, {Role: "escalation", Route: draft}, {Role: "repair", Route: final}}},
		}
		base := &CopilotAutoPlan{
			selection: selection, store: store, owner: owner, ownerScope: ownerScope,
			ownerAliasScopes: []uuid.UUID{copilotOwnerScope(caller, session, "alias:"+alias)},
			turn:             CopilotTurn{scope: scope, session: scope, interaction: uuid.New(), task: uuid.New(), history: history},
		}
		base.tools = &copilotToolHistory{group: base.turn.interaction}
		return base.NextPhase(2, "private handoff", 3)
	}
	issue := func(p *CopilotAutoPlan, delivery *CopilotDelivery, format translator.Format, raw string) {
		t.Helper()
		if err := writer.ObserveDelivery(ctx, delivery, p, p.turn, format, ojson.Parse(raw)); err != nil {
			t.Fatal(err)
		}
	}

	const credentialA = "account-a/version-1"
	planA := makePlan("account-a", credentialA, "branch one")
	var delivery CopilotDelivery
	const added = `{"type":"response.output_item.added","item":{"call_id":"call-a","id":"item-a"}}`
	issue(planA, &delivery, translator.FormatOpenAI, `{"choices":[{"delta":{"tool_calls":[{"id":"native-a"},{"id":"call-b"}]}}]}`)
	issue(planA, &delivery, source, added)
	writes := len(backend.writes)
	issue(planA, &delivery, source, strings.Replace(added, ".added", ".done", 1))
	if len(backend.writes) != writes {
		t.Fatal("a repeated tool event wrote to KV again")
	}
	if writes < 3 || !strings.HasPrefix(backend.writes[0], copilotAutoKVPrefix+"plan:") {
		t.Fatalf("the persisted plan must precede the links: %v", backend.writes)
	}
	for _, key := range backend.writes[1:] {
		raw, _, errGet := backend.KVGet(ctx, key)
		if errGet != nil || bytes.Contains(raw, []byte(grant)) {
			t.Fatalf("token escaped the private plan record or KV read failed: %v", errGet)
		}
	}
	planB := makePlan("account-b", "account-b/version-1", "branch two")
	issue(planB, &CopilotDelivery{}, source, `{"output":[{"call_id":"call-a"},{"call_id":"call-c"}]}`)
	makeReq := func(prompt string, ids ...string) cliproxyexecutor.Request {
		items := []string{fmt.Sprintf(`{"role":"user","content":%q}`, prompt)}
		for _, id := range ids {
			items = append(items, fmt.Sprintf(`{"type":"function_call_output","call_id":%q,"output":"result"}`, id))
		}
		return cliproxyexecutor.Request{Model: model, Payload: []byte(`{"input":[` + strings.Join(items, ",") + `]}`)}
	}
	for _, tc := range []struct {
		name, model, caller, session, prompt, want string
		calls                                      []string
		err                                        error
	}{
		{"public parallel IDs", model, caller, session, "branch one", "account-a", []string{"call-b", "call-a"}, nil},
		{"native and visible IDs", model, caller, session, "branch one", "account-a", []string{"native-a", "call-a"}, nil},
		{"alias and recycled call", alias, caller, session, "branch two", "account-b", []string{"call-a", "call-c"}, nil},
		{"recycled call without its history", model, caller, session, "unknown", "", []string{"call-a"}, errCopilotTurnAmbiguous},
		{"mixed branches", model, caller, session, "branch one", "", []string{"call-b", "call-c"}, errCopilotTurnAmbiguous},
		{"missing", model, caller, session, "branch one", "", []string{"missing"}, nil},
		{"wrong caller", model, "caller-b", session, "branch one", "", []string{"call-a"}, nil},
		{"wrong session", model, caller, "other-session", "branch one", "", []string{"call-a"}, nil},
		{"wrong tier", copilot.FusionHighModel, caller, session, "branch one", "", []string{"call-a"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := cliproxyexecutor.Options{SourceFormat: source, Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: tc.caller}}
			owner, err := reader.ContinuationOwner(ctx, tc.model, tc.session, makeReq(tc.prompt, tc.calls...), opts, true, clock)
			if owner != tc.want || !errors.Is(err, tc.err) {
				t.Fatalf("owner=%q, err=%v, want %q, %v", owner, err, tc.want, tc.err)
			}
		})
	}
	opts := cliproxyexecutor.Options{SourceFormat: source, Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: caller}}
	req := makeReq("branch one", "call-a", "call-b")
	selectModel := func(copilot.AutoRequest, *copilot.PlanLookup) (copilot.AutoSelection, error) {
		t.Fatal("tool continuation selected a new model")
		return copilot.AutoSelection{}, nil
	}
	use := func(p *CopilotAutoPlan, toolResult bool) error {
		if !toolResult || p.turn != planA.turn || p.replay != planA.replay || p.SessionToken() != grant ||
			p.Route().Info.ID != "repair-model" || p.Step().Role != "repair" || p.handoff != "private handoff" || p.draftMessages != 3 ||
			!p.RepeatsAnsweredTool(translator.FormatOpenAI, ojson.Parse(`{"choices":[{"delta":{"tool_calls":[{"id":"native-a"}]}}]}`)) {
			t.Fatal("recovered plan did not preserve the repair phase and its delivered tools")
		}
		return nil
	}
	if err := reader.Plan(ctx, "account-a", credentialA, session, nil, req, opts, false, nil, true, true, clock, selectModel, use); err != nil {
		t.Fatal(err)
	}
	if err := reader.Plan(ctx, "account-a", "account-a/version-2", session, nil, req, opts, false, nil, true, true, clock, selectModel, use); !errors.Is(err, errCopilotTurnMissing) {
		t.Fatalf("a changed credential version resolved the old plan: %v", err)
	}
	backend.unavailable = true
	if _, err := reader.ContinuationOwner(ctx, model, session, req, opts, true, clock); !errors.Is(err, errCopilotKVUnavailable) {
		t.Fatalf("KV failure reported as %v", err)
	}
	unpublished := makePlan("account-a", credentialA, "failed delivery")
	root := ojson.Parse(`{"output":[{"call_id":"unpublished-call"}]}`)
	if err := writer.ObserveDelivery(ctx, &CopilotDelivery{}, unpublished, unpublished.turn, source, root); !errors.Is(err, errCopilotKVUnavailable) {
		t.Fatalf("failed publication reported as %v", err)
	}
	backend.unavailable = false
	if owner, err := reader.ContinuationOwner(ctx, model, session, makeReq("failed delivery", "unpublished-call"), opts, true, clock); owner != "" || err != nil {
		t.Fatalf("failed publication left an owner: %q, %v", owner, err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := reader.ContinuationOwner(ctx, model, session, req, opts, true, clock); !errors.Is(err, errCopilotTurnExpired) {
		t.Fatalf("expired link reported as %v", err)
	}
}

func TestCopilotSharedHistoryReferenceErrors(t *testing.T) {
	backend := newCopilotTestKV(t)
	now := time.Now()
	scope := uuid.New()
	plan := &CopilotAutoPlan{store: &copilotAutoStore{now: func() time.Time { return now }}, turn: CopilotTurn{scope: scope}}
	router := NewCopilotAutoRouter(NewCopilotTurnLinks())
	for _, kind := range []string{"response:", "item:"} {
		for _, tc := range []struct {
			name            string
			expiry          time.Duration
			link, ambiguous bool
			want            error
		}{
			{"missing", 0, false, false, copilotAutoHistoryError()},
			{"expired", -time.Minute, false, true, errCopilotTurnExpired},
			{"conflict", time.Minute, false, true, errCopilotTurnAmbiguous},
			{"expired link", -time.Minute, true, false, errCopilotTurnExpired},
			{"conflicting link", time.Minute, true, true, errCopilotTurnAmbiguous},
		} {
			t.Run(kind+tc.name, func(t *testing.T) {
				id := tc.name
				if tc.expiry != 0 {
					key := copilotAutoKVPrefix + kind + copilotAutoResponseKey(scope, id).String()
					if tc.link {
						key = copilotAutoKVPrefix + "link:" + copilotTurnLinkKey(scope, kind, id, uuid.Nil).String()
					}
					record := fmt.Appendf(nil, `{"ExpiresAt":%q,"Ambiguous":%t}`, now.Add(tc.expiry).Format(time.RFC3339Nano), tc.ambiguous)
					if _, err := backend.KVSet(t.Context(), key, record, kvstore.KVSetOptions{PX: time.Hour}); err != nil {
						t.Fatal(err)
					}
				}
				payload := fmt.Appendf(nil, `{"previous_response_id":%q,"input":"continue"}`, id)
				if kind == "item:" {
					payload = fmt.Appendf(nil, `{"input":[{"type":"item_reference","id":%q}]}`, id)
				}
				if _, err := router.PrepareHistory(t.Context(), plan, payload, translator.FormatOpenAIResponse); !errors.Is(err, tc.want) {
					t.Fatalf("reference error = %v, want %v", err, tc.want)
				}
			})
		}
	}
}
