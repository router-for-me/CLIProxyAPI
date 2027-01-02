package auth_test

import (
	"reflect"
	"testing"

	"github.com/MoeForge/moego/json"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestCredentialFieldPatchHeadersIgnoreCase(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
		want  map[string]string
	}{
		{"replace", `"new"`, map[string]string{"x-test": "new", "X-Keep": "kept"}},
		{"remove", `""`, map[string]string{"X-Keep": "kept"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &coreauth.Auth{
				Metadata: map[string]any{"headers": map[string]any{
					"X-Test": "old", "X-TEST": "older", "X-Keep": "kept",
				}},
				Attributes: map[string]string{
					"header:X-Test": "old", "header:X-TEST": "older", "header:X-Keep": "kept",
				},
			}
			patch, err := sdkauth.ParseCredentialFieldPatch(map[string]json.RawMessage{
				"headers": json.RawMessage(`{" x-test ":` + tc.value + `}`),
			})
			if err != nil {
				t.Fatal(err)
			}
			patch.Apply(a)
			if got := coreauth.ExtractCustomHeadersFromMetadata(a.Metadata); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("headers = %v, want %v", got, tc.want)
			}
			wantAttributes := make(map[string]string, len(tc.want))
			for key, value := range tc.want {
				wantAttributes["header:"+key] = value
			}
			if !reflect.DeepEqual(a.Attributes, wantAttributes) {
				t.Fatalf("attributes = %v, want %v", a.Attributes, wantAttributes)
			}
		})
	}
}
