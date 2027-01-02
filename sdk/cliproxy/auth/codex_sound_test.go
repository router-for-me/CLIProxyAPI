package auth_test

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestCodexSoundCredentials(t *testing.T) {
	for _, tc := range []struct {
		name, model string
		modify      func(*auth.Auth)
		force       bool
		excluded    []string
		want        bool
	}{
		{"direct", "codex-sound", nil, false, nil, true},
		{"prefix", "team/codex-sound", nil, true, nil, true},
		{"wrong prefix", "other/codex-sound", nil, false, nil, false},
		{"missing prefix", "codex-sound", nil, true, nil, false},
		{"wrong model", "gpt-5", nil, false, nil, false},
		{"global exclusion", "team/codex-sound", nil, false, []string{"Codex-*"}, false},
		{"credential exclusion", "codex-sound", func(a *auth.Auth) { a.Attributes["excluded_models"] = "foo,*sound" }, false, nil, false},
		{"credential override", "codex-sound", func(a *auth.Auth) { a.Attributes["excluded_models"] = "foo" }, false, []string{"*"}, true},
		{"disabled", "codex-sound", func(a *auth.Auth) { a.Disabled = true }, false, nil, false},
		{"other provider", "codex-sound", func(a *auth.Auth) { a.Provider = "xai" }, false, nil, false},
		{"custom upstream", "codex-sound", func(a *auth.Auth) { a.Attributes["base_url"] = "https://example.org" }, false, nil, false},
		{"api key", "codex-sound", func(a *auth.Auth) { a.Attributes["api_key"] = "key" }, false, nil, false},
		{"SIWC", "codex-sound", func(a *auth.Auth) { a.Metadata["use_siwc"] = true }, false, nil, false},
		{"missing token", "codex-sound", func(a *auth.Auth) { delete(a.Metadata, "access_token") }, false, nil, false},
		{"missing account", "codex-sound", func(a *auth.Auth) { delete(a.Metadata, "account_id") }, false, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &auth.Auth{Provider: "codex", Prefix: "team", Attributes: map[string]string{}, Metadata: map[string]any{"account_id": "acct", "access_token": "token"}}
			if tc.modify != nil {
				tc.modify(a)
			}
			token, account, ok := auth.CodexSoundCredentials(t.Context(), a, nil, tc.model, tc.force, tc.excluded)
			if ok != tc.want || (ok && (token != "token" || account != "acct")) || (!ok && (token != "" || account != "")) {
				t.Errorf("unexpected credentials, eligible = %v", ok)
			}
		})
	}
}

type soundTestExecutor struct{ auth.ProviderExecutor }

func (soundTestExecutor) Identifier() string { return "codex" }

func TestSelectCodexSoundAuth(t *testing.T) {
	m := auth.NewManager(nil, &auth.FillFirstSelector{}, nil)
	m.RegisterExecutor(soundTestExecutor{})
	for _, a := range []*auth.Auth{
		{ID: "first", Provider: "codex", Attributes: map[string]string{"api_key": "key", "priority": "100"}},
		{ID: "second", Provider: "codex", Prefix: "other", Metadata: map[string]any{"account_id": "a", "access_token": "a"}},
		{ID: "third", Provider: "codex", Prefix: "team", Metadata: map[string]any{"account_id": "b", "access_token": "b"}},
	} {
		if _, err := m.Register(t.Context(), a); err != nil {
			t.Fatal(err)
		}
	}
	opts := executor.Options{}
	tried := map[string]struct{}{}
	got, err := m.SelectCodexSoundAuth(t.Context(), "team/codex-sound", true, nil, opts, tried)
	if err != nil || got == nil || got.ID != "third" || len(tried) != 0 {
		t.Fatalf("selection did not respect account restrictions: %v", err)
	}
	tried[got.ID] = struct{}{}
	if got, err = m.SelectCodexSoundAuth(t.Context(), "team/codex-sound", true, nil, opts, tried); err == nil || got != nil {
		t.Fatal("reselected an excluded account")
	}
	opts.Metadata = map[string]any{executor.PinnedAuthMetadataKey: "first"}
	if got, err = m.SelectCodexSoundAuth(t.Context(), "codex-sound", false, nil, opts, nil); err == nil || got != nil {
		t.Fatal("pinned API key or fallback incorrectly accepted")
	}
}
