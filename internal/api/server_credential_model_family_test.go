package api

import (
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/MoeForge/moego/json"
	management "github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestCredentialModelFamilyRoutes(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")
	const id = "route-fixture"
	reg := registry.GetGlobalRegistry()
	t.Cleanup(func() { reg.UnregisterClient(id) })
	const high = "slot/gemini-demo-high"
	const low = "slot/gemini-demo-low"
	const family = "slot/gemini-demo"
	reg.RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: low, Type: "antigravity", OwnedBy: "fixture", DisplayName: "First"}, {ID: high}})
	calls := 0
	complete := true
	s := newTestServerWithOptions(t, WithLocalManagementPassword("fixture-key"), WithCredentialModelMetadata(func(a *coreauth.Auth, epoch uint64, models []*registry.ModelInfo) (map[string]management.CredentialModelMetadata, bool) {
		calls++
		if a.ID != id || epoch != reg.ClientRegistrationEpoch(id) {
			t.Fatal("wrong credential or epoch")
		}
		return map[string]management.CredentialModelMetadata{low: {Selectable: "yes", FamilyID: family, ThinkingLevel: "low", TierRoles: []string{"pro"}}, high: {FamilyID: family, ThinkingLevel: "high"}}, complete
	}))
	cfg := s.cfg.CloneForRuntime()
	cfg.RemoteManagement.SecretKey = "configured-fixture"
	s.mgmt.SetConfig(cfg)
	if _, err := s.handlers.AuthManager.Register(t.Context(), &coreauth.Auth{ID: id, Provider: "antigravity"}); err != nil {
		t.Fatal(err)
	}
	const v0 = "/v0/management/auth-files/models"
	const v8 = "/v8/management/credentials/models"
	check := func(path, want string, wantCalls int) {
		t.Helper()
		req := httptest.NewRequest("GET", path+"?name="+id, nil)
		req.RemoteAddr = "127.0.0.1:9000"
		req.Header.Set("X-Management-Key", "fixture-key")
		r := httptest.NewRecorder()
		s.engine.ServeHTTP(r, req)
		var got, expected any
		if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &got) != nil || json.Unmarshal([]byte(want), &expected) != nil || !reflect.DeepEqual(got, expected) || calls != wantCalls {
			t.Fatalf("%s: code=%d calls=%d body=%s", path, r.Code, calls, r.Body.String())
		}
	}
	const rows = `[{"id":"slot/gemini-demo-low","display_name":"First","type":"antigravity","owned_by":"fixture"},{"id":"slot/gemini-demo-high"}]`
	check(v0, `{"models":`+rows+`}`, 0)
	check(v8, `{"model_family_status":"complete","models":[{"id":"slot/gemini-demo-low","display_name":"First","type":"antigravity","owned_by":"fixture","selectable":"yes","family_id":"slot/gemini-demo","thinking_level":"low","tier_roles":["pro"]},{"id":"slot/gemini-demo-high","selectable":"unknown","family_id":"slot/gemini-demo","thinking_level":"high"}],"model_families":[{"id":"slot/gemini-demo","members":[{"id":"slot/gemini-demo-low","level":"low"},{"id":"slot/gemini-demo-high","level":"high"}]}]}`, 1)
	complete = false
	check(v8, `{"models":[{"id":"slot/gemini-demo-low","display_name":"First","type":"antigravity","owned_by":"fixture","selectable":"yes"},{"id":"slot/gemini-demo-high","selectable":"unknown"}],"model_family_status":"unavailable"}`, 2)
	reg.UnregisterClient(id)
	complete = true
	check(v8, `{"models":[],"model_families":[],"model_family_status":"complete"}`, 3)
	check(v0, `{"models":[]}`, 3)
}
