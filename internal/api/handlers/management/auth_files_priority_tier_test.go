package management

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestPatchAuthFileFields_PriorityTierNames(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")
	manager := coreauth.NewManager(&memoryAuthStore{}, nil, nil)
	record := &coreauth.Auth{
		ID: "kiro.json", FileName: "kiro.json", Provider: "kiro",
		Attributes: map[string]string{"path": "/tmp/kiro.json"},
		Metadata:   map[string]any{"type": "kiro"},
	}
	if _, errRegister := manager.Register(context.Background(), record); errRegister != nil {
		t.Fatal(errRegister)
	}
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)
	patch := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		req := httptest.NewRequest(http.MethodPatch, "/v0/management/auth-files/fields", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		ctx.Request = req
		h.PatchAuthFileFields(ctx)
		return rec
	}

	cases := []struct {
		body     string
		wantAttr string
	}{
		{`{"name":"kiro.json","priority":"reserve"}`, "-100"},
		{`{"name":"kiro.json","priority":"Preference"}`, "100"},
		{`{"name":"kiro.json","priority":7}`, "7"},
		{`{"name":"kiro.json","priority":"normal"}`, ""},
	}
	for _, tc := range cases {
		if rec := patch(tc.body); rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d body %s", tc.body, rec.Code, rec.Body.String())
		}
		updated, _ := manager.GetByID("kiro.json")
		if got := updated.Attributes["priority"]; got != tc.wantAttr {
			t.Fatalf("%s: priority attribute = %q, want %q", tc.body, got, tc.wantAttr)
		}
	}

	if rec := patch(`{"name":"kiro.json","priority":"urgent"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown tier: status %d, want 400", rec.Code)
	}
}
