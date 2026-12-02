package helps_test

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
)

func TestAICodeStagingPreservesMixedCredits(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"nested", `{"request":{"enabledCreditTypes":[2,4,"GOOGLE_ONE_AI"]}}`},
		{"top_level_alias", `{"enabled_credit_types":[2,4,"GOOGLE_ONE_AI"],"request":{}}`},
		{"separate_paid_signal", `{"request":{"enabledCreditTypes":[2,4],"aicode":{"enabledCredits":["GOOGLE_ONE_AI"]}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDocString(tc.body)
			helps.StageAntigravityAICodeDefaultsDoc(doc, helps.AICodeFramingOptions{})
			if got := doc.Get("request.enabledCreditTypes").Raw; got != `[2,"GOOGLE_ONE_AI"]` {
				t.Fatalf("staged credit types = %s; want valid caller credits retained alongside GOOGLE_ONE_AI", got)
			}
		})
	}
}
