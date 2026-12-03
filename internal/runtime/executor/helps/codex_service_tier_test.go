package helps

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
	auth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestCodexServiceTier(t *testing.T) {
	for _, tc := range []struct{ plan, want string }{{"promax", "ultrafast"}, {"pro", "priority"}, {"", "priority"}} {
		t.Run(tc.plan, func(t *testing.T) {
			a := &auth.Auth{Provider: "codex", Attributes: map[string]string{"plan_type": tc.plan, "auth_kind": "oauth"}}
			doc := ojson.NewDocString(`{"service_tier":"ultrafast"}`)
			NormalizeCodexServiceTierDoc(doc, a)
			if got := doc.Get("service_tier").String(); got != tc.want {
				t.Fatalf("tier = %q, want %q", got, tc.want)
			}
			if err := ValidateCodexServiceTier(doc.Bytes(), a); err != nil {
				t.Fatal(err)
			}
			if tc.plan != "promax" {
				_ = doc.Set("service_tier", "ultrafast")
				if err := ValidateCodexServiceTier(doc.Bytes(), a); err == nil {
					t.Fatal("configured ultrafast was not rejected")
				}
			}
		})
	}
}
