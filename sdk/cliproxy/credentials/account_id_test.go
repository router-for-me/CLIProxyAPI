package credentials

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestExecutionOptionsAndDispatchProjectAccountID(t *testing.T) {
	source := map[string]any{
		"api-key":    "sk-ant-1",
		"base-url":   "https://api.anthropic.com",
		"account-id": "  acct-claude-1  ",
	}
	opts, errExec := ExecutionOptionsFromConfig("claude", source, nil)
	if errExec != nil {
		t.Fatalf("ExecutionOptionsFromConfig() error = %v", errExec)
	}
	if got, _ := opts["account-id"].(string); got != "acct-claude-1" {
		t.Fatalf("opts[account-id] = %q, want %q", got, "acct-claude-1")
	}

	attrs := map[string]string{"base_url": "https://api.anthropic.com"}
	meta := map[string]any{}
	var pool *auth.ProxyConnectionPoolOverride
	if errDispatch := DispatchOptions("claude", opts, attrs, meta, &pool); errDispatch != nil {
		t.Fatalf("DispatchOptions() error = %v", errDispatch)
	}
	if got := attrs[auth.AttributeConfiguredAccountID]; got != "acct-claude-1" {
		t.Fatalf("attrs[%s] = %q, want %q", auth.AttributeConfiguredAccountID, got, "acct-claude-1")
	}
	if _, leaked := attrs["account_id"]; leaked {
		t.Fatalf("attrs[account_id] must not be populated for configured API keys")
	}
	credOpts, _ := meta["credential_options"].(map[string]any)
	if _, leaked := credOpts["account-id"]; leaked {
		t.Fatalf("meta[credential_options] leaked account-id: %#v", credOpts)
	}

	// Clearing account-id through ExecutionOptionsFromConfig -> DispatchOptions
	// must overwrite legacy stored values and remove the projected attribute.
	for _, tc := range []struct {
		name  string
		value any
	}{
		{name: "empty_string", value: ""},
		{name: "whitespace", value: "   "},
		{name: "nil", value: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runAttrs := map[string]string{
				"base_url":                        "https://api.anthropic.com",
				auth.AttributeConfiguredAccountID: "acct-claude-1",
			}
			runMeta := map[string]any{}
			var runPool *auth.ProxyConnectionPoolOverride
			legacy := map[string]any{"account-id": "acct-claude-1"}
			clearSource := map[string]any{
				"api-key":    "sk-ant-1",
				"base-url":   "https://api.anthropic.com",
				"account-id": tc.value,
			}
			clearOpts, errClear := ExecutionOptionsFromConfig("claude", clearSource, legacy)
			if errClear != nil {
				t.Fatalf("ExecutionOptionsFromConfig(clear) error = %v", errClear)
			}
			gotClear, present := clearOpts["account-id"]
			if !present || gotClear != "" {
				t.Fatalf("clearOpts[account-id] = (%#v, %v), want (%q, true)", gotClear, present, "")
			}
			if legacy["account-id"] != "acct-claude-1" {
				t.Fatalf("legacy map was mutated: %#v", legacy)
			}
			if errDispatch := DispatchOptions("claude", clearOpts, runAttrs, runMeta, &runPool); errDispatch != nil {
				t.Fatalf("DispatchOptions(clear) error = %v", errDispatch)
			}
			if _, exists := runAttrs[auth.AttributeConfiguredAccountID]; exists {
				t.Fatalf("expected %s to be deleted when cleared, attrs=%#v", auth.AttributeConfiguredAccountID, runAttrs)
			}
			if runAttrs["base_url"] != "https://api.anthropic.com" {
				t.Fatalf("unrelated base_url attribute was lost: %#v", runAttrs)
			}
			runCredOpts, _ := runMeta["credential_options"].(map[string]any)
			if _, leaked := runCredOpts["account-id"]; leaked {
				t.Fatalf("meta[credential_options] leaked cleared account-id: %#v", runCredOpts)
			}
		})
	}
}

func TestExecutionOptionsOpenAICompatAccountIDFallbackOverrideAndClear(t *testing.T) {
	t.Run("inherits_group_default", func(t *testing.T) {
		source := map[string]any{
			"name":       "openrouter",
			"base-url":   "https://openrouter.ai/api/v1",
			"account-id": "acct-group",
			"api-key-entries": []any{
				map[string]any{"api-key": "sk-or-1"},
			},
		}
		opts, errExec := ExecutionOptionsFromConfig("openrouter", source, nil)
		if errExec != nil {
			t.Fatalf("ExecutionOptionsFromConfig() error = %v", errExec)
		}
		if got, _ := opts["account-id"].(string); got != "acct-group" {
			t.Fatalf("opts[account-id] = %q, want %q", got, "acct-group")
		}
		attrs := map[string]string{}
		meta := map[string]any{}
		var pool *auth.ProxyConnectionPoolOverride
		if errDispatch := DispatchOptions("openrouter", opts, attrs, meta, &pool); errDispatch != nil {
			t.Fatalf("DispatchOptions() error = %v", errDispatch)
		}
		if attrs[auth.AttributeConfiguredAccountID] != "acct-group" {
			t.Fatalf("attrs[%s] = %q, want %q", auth.AttributeConfiguredAccountID, attrs[auth.AttributeConfiguredAccountID], "acct-group")
		}
		credOpts, _ := meta["credential_options"].(map[string]any)
		if _, leaked := credOpts["account-id"]; leaked {
			t.Fatalf("meta[credential_options] leaked account-id: %#v", credOpts)
		}
	})

	t.Run("key_overrides_group", func(t *testing.T) {
		source := map[string]any{
			"name":       "openrouter",
			"base-url":   "https://openrouter.ai/api/v1",
			"account-id": "acct-group",
			"api-key-entries": []any{
				map[string]any{"api-key": "sk-or-2", "account-id": "acct-key-2"},
			},
		}
		opts, errExec := ExecutionOptionsFromConfig("openrouter", source, nil)
		if errExec != nil {
			t.Fatalf("ExecutionOptionsFromConfig() error = %v", errExec)
		}
		if got, _ := opts["account-id"].(string); got != "acct-key-2" {
			t.Fatalf("opts[account-id] = %q, want %q", got, "acct-key-2")
		}
	})

	t.Run("blank_key_falls_back_to_group_default", func(t *testing.T) {
		source := map[string]any{
			"name":       "openrouter",
			"base-url":   "https://openrouter.ai/api/v1",
			"account-id": "acct-group",
			"api-key-entries": []any{
				map[string]any{"api-key": "sk-or-2", "account-id": "   "},
			},
		}
		opts, errExec := ExecutionOptionsFromConfig("openrouter", source, map[string]any{"account-id": "acct-old-key"})
		if errExec != nil {
			t.Fatalf("ExecutionOptionsFromConfig() error = %v", errExec)
		}
		if got, _ := opts["account-id"].(string); got != "acct-group" {
			t.Fatalf("opts[account-id] = %q, want %q", got, "acct-group")
		}
		attrs := map[string]string{auth.AttributeConfiguredAccountID: "acct-old-key"}
		meta := map[string]any{}
		var pool *auth.ProxyConnectionPoolOverride
		if errDispatch := DispatchOptions("openrouter", opts, attrs, meta, &pool); errDispatch != nil {
			t.Fatalf("DispatchOptions() error = %v", errDispatch)
		}
		if attrs[auth.AttributeConfiguredAccountID] != "acct-group" {
			t.Fatalf("attrs[%s] = %q, want %q", auth.AttributeConfiguredAccountID, attrs[auth.AttributeConfiguredAccountID], "acct-group")
		}
	})

	t.Run("key_clear_without_group_default_removes_attribute", func(t *testing.T) {
		source := map[string]any{
			"name":     "openrouter",
			"base-url": "https://openrouter.ai/api/v1",
			"api-key-entries": []any{
				map[string]any{"api-key": "sk-or-2", "account-id": ""},
			},
		}
		opts, errExec := ExecutionOptionsFromConfig("openrouter", source, map[string]any{"account-id": "acct-old-key"})
		if errExec != nil {
			t.Fatalf("ExecutionOptionsFromConfig() error = %v", errExec)
		}
		got, present := opts["account-id"]
		if !present || got != "" {
			t.Fatalf("opts[account-id] = (%#v, %v), want (%q, true)", got, present, "")
		}
		attrs := map[string]string{auth.AttributeConfiguredAccountID: "acct-old-key"}
		meta := map[string]any{}
		var pool *auth.ProxyConnectionPoolOverride
		if errDispatch := DispatchOptions("openrouter", opts, attrs, meta, &pool); errDispatch != nil {
			t.Fatalf("DispatchOptions() error = %v", errDispatch)
		}
		if _, exists := attrs[auth.AttributeConfiguredAccountID]; exists {
			t.Fatalf("expected %s to be deleted when cleared on key entry, attrs=%#v", auth.AttributeConfiguredAccountID, attrs)
		}
		credOpts, _ := meta["credential_options"].(map[string]any)
		if _, leaked := credOpts["account-id"]; leaked {
			t.Fatalf("meta[credential_options] leaked account-id: %#v", credOpts)
		}
	})

	t.Run("group_clear_removes_attribute", func(t *testing.T) {
		source := map[string]any{
			"name":       "openrouter",
			"base-url":   "https://openrouter.ai/api/v1",
			"account-id": "",
			"api-key-entries": []any{
				map[string]any{"api-key": "sk-or-2"},
			},
		}
		opts, errExec := ExecutionOptionsFromConfig("openrouter", source, map[string]any{"account-id": "acct-group"})
		if errExec != nil {
			t.Fatalf("ExecutionOptionsFromConfig() error = %v", errExec)
		}
		attrs := map[string]string{auth.AttributeConfiguredAccountID: "acct-group"}
		meta := map[string]any{}
		var pool *auth.ProxyConnectionPoolOverride
		if errDispatch := DispatchOptions("openrouter", opts, attrs, meta, &pool); errDispatch != nil {
			t.Fatalf("DispatchOptions() error = %v", errDispatch)
		}
		if _, exists := attrs[auth.AttributeConfiguredAccountID]; exists {
			t.Fatalf("expected %s to be deleted when cleared on group, attrs=%#v", auth.AttributeConfiguredAccountID, attrs)
		}
	})
}
