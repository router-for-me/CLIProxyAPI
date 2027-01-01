package multiagentv2

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
)

const preparedToolsFixture = `{"input":[{"type":"additional_tools","tools":[{"type":"namespace","name":"collaboration","tools":[
	{"type":"function","name":"followup_task","description":"Original description.","parameters":{"properties":{"message":{"type":"string","encrypted":true}}}},
	{"type":"function","name":"send_message","parameters":{"properties":{"message":{"type":"string","encrypted":true}}}},
	{"type":"function","name":"spawn_agent","description":"Spawns an agent.","parameters":{"properties":{"message":{"type":"string","encrypted":true}}}}
]}]}]}`

func newPreparedToolsTestContext() (context.Context, http.Header) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.180.0-alpha.5.1")
	return context.WithValue(context.Background(), "gin", c), c.Request.Header
}

func TestPreparedToolsRestoreAfterHistoryExpansion(t *testing.T) {
	ctx, headers := newPreparedToolsTestContext()
	doc := ojson.NewDocString(preparedToolsFixture)
	if changed, _ := PrepareCodexMultiAgentV2ToolsDoc(doc, ctx, headers, true, false); !changed {
		t.Fatal("fixture was not prepared")
	}
	if doc.Get("input.0.tools.0.tools.0.parameters.properties.message.encrypted").Exists() {
		t.Fatal("fixture must reach the executor with its original flag removed")
	}
	// A continuation prepends earlier messages before the current declarations.
	replay := ojson.NewDocString(`{"input":[{"type":"message","role":"user","content":"earlier"}]}`)
	_ = replay.SetRaw("input.1", doc.Get("input.0").Raw)
	if !RestorePreparedCodexMultiAgentV2ToolsDoc(replay, ctx) {
		t.Fatal("expanded history did not recover its native declaration")
	}
	for _, path := range []string{"input.1.tools.0.tools.0", "input.1.tools.0.tools.1", "input.1.tools.0.tools.2"} {
		if replay.Get(path+".parameters.properties.message.encrypted").Type != ojson.True {
			t.Fatalf("original encryption annotation was not restored at %s", path)
		}
	}
	// Restoring a selected attempt must not change the shared prepared request.
	if doc.Get("input.0.tools.0.tools.0.parameters.properties.message.encrypted").Exists() {
		t.Fatal("restoration modified the input reused by another route")
	}
}

func TestPreparedToolsRestoreDoesNotOverwriteInterceptors(t *testing.T) {
	ctx, headers := newPreparedToolsTestContext()
	doc := ojson.NewDocString(preparedToolsFixture)
	PrepareCodexMultiAgentV2ToolsDoc(doc, ctx, headers, true, false)
	_ = doc.Set("input.0.tools.0.tools.0.description", "Intentional interceptor change.")
	RestorePreparedCodexMultiAgentV2ToolsDoc(doc, ctx)
	if doc.Get("input.0.tools.0.tools.0.parameters.properties.message.encrypted").Exists() {
		t.Fatal("restoration must not replace an interceptor's edited declaration")
	}
	if doc.Get("input.0.tools.0.tools.0.description").String() != "Intentional interceptor change." {
		t.Fatal("interceptor description was overwritten")
	}
}

func TestPreparedToolsLeaveUnchangedDuplicatesAndOtherNamespacesAlone(t *testing.T) {
	ctx, headers := newPreparedToolsTestContext()
	doc := ojson.NewDocString(preparedToolsFixture)
	original := doc.Get("input.0.tools.0").Raw
	_ = doc.SetRaw("tools.0", original)
	_ = doc.SetRaw("tools.1", original)
	_ = doc.Set("tools.1.name", "custom_tools")
	_ = doc.Delete("input.0.tools.0.tools.0.parameters.properties.message.encrypted")
	PrepareCodexMultiAgentV2ToolsDoc(doc, ctx, headers, true, false)
	if !RestorePreparedCodexMultiAgentV2ToolsDoc(doc, ctx) {
		t.Fatal("native declaration was not restored")
	}
	if doc.Get("tools.0.tools.0.parameters.properties.message.encrypted").Type != ojson.True {
		t.Fatal("native collaboration annotation was not recovered")
	}
	for _, path := range []string{"tools.1.tools.0", "input.0.tools.0.tools.0"} {
		if doc.Get(path + ".parameters.properties.message.encrypted").Exists() {
			t.Fatalf("restoration annotated an unrelated or unchanged declaration at %s", path)
		}
	}
}

func TestPreparedToolsDoNotLeakAcrossWebSocketTurns(t *testing.T) {
	for _, next := range []struct {
		name    string
		payload string
		enabled bool
	}{
		{"omitted tools", `{"input":[]}`, true},
		{"optimization disabled", preparedToolsFixture, false},
	} {
		t.Run(next.name, func(t *testing.T) {
			ctx, headers := newPreparedToolsTestContext()
			first := ojson.NewDocString(preparedToolsFixture)
			PrepareCodexMultiAgentV2ToolsDoc(first, ctx, headers, true, false)
			PrepareCodexMultiAgentV2ToolsDoc(ojson.NewDocString(next.payload), ctx, headers, next.enabled, false)
			if RestorePreparedCodexMultiAgentV2ToolsDoc(first, ctx) {
				t.Fatal("a later turn reused the first turn's snapshot")
			}
		})
	}
}

func TestPreparedToolsDoNotSubstituteUnchangedDeclarations(t *testing.T) {
	for _, tc := range []struct {
		name, changedPath, unchangedPath, removePath, remainingPath string
	}{
		{"removed top-level tool", "tools.0", "input.0.tools.0", "tools", "input.0.tools.0.tools.0"},
		{"shifted input item", "input.0.tools.0", "input.1.tools.0", "input.0", "input.0.tools.0.tools.0"},
		{"shifted namespace", "tools.0", "tools.1", "tools.0", "tools.0.tools.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, headers := newPreparedToolsTestContext()
			doc := ojson.NewDocString(`{}`)
			const namespace = `{"type":"namespace","name":"collaboration","tools":[{"type":"function","name":"followup_task","parameters":{"properties":{"message":{"type":"string","encrypted":true}}}}]}`
			_ = doc.SetRaw(tc.changedPath, namespace)
			_ = doc.SetRaw(tc.unchangedPath, namespace)
			for _, path := range []string{"input.0", "input.1"} {
				if doc.Get(path).Exists() {
					_ = doc.Set(path+".type", "additional_tools")
				}
			}
			_ = doc.Delete(tc.unchangedPath + ".tools.0.parameters.properties.message.encrypted")
			PrepareCodexMultiAgentV2ToolsDoc(doc, ctx, headers, true, false)
			_ = doc.Delete(tc.removePath)
			before := doc.String()
			if RestorePreparedCodexMultiAgentV2ToolsDoc(doc, ctx) || doc.String() != before {
				t.Fatal("restoration substituted an unchanged declaration for a removed original")
			}
			if !doc.Get(tc.remainingPath).Exists() {
				t.Fatal("unchanged declaration is missing from the regression fixture")
			}
		})
	}
}
