package helps

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCopilotItemReferenceOwnerIsolation(t *testing.T) {
	router := NewCopilotAutoRouter(NewCopilotTurnLinks())
	scope := copilotOwnerScope("caller", "session", copilot.HydraFusion)
	for _, tc := range []struct{ owner, id string }{{"account-a", "item-a"}, {"account-b", "item-b"}, {"account-a", "item-c"}} {
		plan := &CopilotAutoPlan{
			owner: tc.owner, ownerScope: scope,
			ownerAliasScopes: []uuid.UUID{copilotOwnerScope("caller", "session", "alias:local-fusion")},
			turn:             CopilotTurn{scope: uuid.New(), interaction: uuid.New()},
		}
		root := ojson.NewDocString(`{"output":[{"type":"message","role":"assistant"}]}`)
		_ = root.Set("output.0.id", tc.id)
		if err := router.ObserveDelivery(t.Context(), nil, plan, plan.turn, translator.FormatOpenAIResponse, ojson.ParseBytes(root.Bytes())); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, model, caller, session, want string
		ids                                []string
	}{
		{"known", copilot.FusionHighModel, "caller", "session", "account-a", []string{"item-a"}},
		{"same owner across turns", copilot.FusionHighModel, "caller", "session", "account-a", []string{"item-a", "item-c"}},
		{"different owners", copilot.FusionHighModel, "caller", "session", "", []string{"item-a", "item-b"}},
		{"unknown", copilot.FusionHighModel, "caller", "session", "", []string{"unknown"}},
		{"partially known", copilot.FusionHighModel, "caller", "session", "", []string{"item-a", "unknown"}},
		{"empty ID", copilot.FusionHighModel, "caller", "session", "", []string{""}},
		{"wrong caller", copilot.FusionHighModel, "other", "session", "", []string{"item-a"}},
		{"wrong session", copilot.FusionHighModel, "caller", "other", "", []string{"item-a"}},
		{"wrong tier", copilot.FusionMaxModel, "caller", "session", "", []string{"item-a"}},
		{"alias", "local-fusion", "caller", "session", "account-a", []string{"item-a"}},
		{"unknown alias", "other-fusion", "caller", "session", "", []string{"item-a"}},
	} {
		for _, format := range []translator.Format{translator.FormatOpenAIResponse, translator.FormatCodex} {
			t.Run(tc.name+"/"+format.String(), func(t *testing.T) {
				input := []map[string]string{{"role": "user", "content": "original"}}
				for _, id := range tc.ids {
					input = append(input, map[string]string{"type": "item_reference", "id": id})
				}
				input = append(input, map[string]string{"role": "user", "content": "follow-up"})
				doc := ojson.NewDocString(`{}`)
				_ = doc.Set("input", input)
				opts := cliproxyexecutor.Options{SourceFormat: format, Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: tc.caller}}
				owner, err := router.ContinuationOwner(t.Context(), tc.model, tc.session, cliproxyexecutor.Request{Payload: doc.Bytes()}, opts, false, nil)
				if owner != tc.want || err != nil {
					t.Fatalf("owner=%q, err=%v, want %q", owner, err, tc.want)
				}
			})
		}
	}
	// A reused public ID from another account must never select either owner.
	plan := &CopilotAutoPlan{owner: "account-b", ownerScope: scope, turn: CopilotTurn{scope: uuid.New(), interaction: uuid.New()}}
	if err := router.ObserveDelivery(t.Context(), nil, plan, plan.turn, translator.FormatOpenAIResponse, ojson.Parse(`{"output":[{"id":"item-a","type":"message","role":"assistant"}]}`)); err != nil {
		t.Fatal(err)
	}
	opts := cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIResponse, Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller"}}
	req := cliproxyexecutor.Request{Payload: []byte(`{"input":[{"type":"item_reference","id":"item-a"},{"role":"user","content":"follow-up"}]}`)}
	if owner, err := router.ContinuationOwner(t.Context(), copilot.FusionHighModel, "session", req, opts, false, nil); owner != "" || err != nil {
		t.Fatalf("ambiguous item selected %q, err=%v", owner, err)
	}
}
