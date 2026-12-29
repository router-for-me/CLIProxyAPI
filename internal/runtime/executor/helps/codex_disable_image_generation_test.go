package helps

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func disableImgModePtr(m config.DisableImageGenerationMode) *config.DisableImageGenerationMode {
	return &m
}

func TestResolveCodexDisableImageGenerationMode(t *testing.T) {
	cfgGlobalOff := &config.Config{
		SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationOff},
		CodexKey: []config.CodexKey{
			{
				APIKey:                 "azure-key",
				BaseURL:                "https://azure.example.invalid/openai/v1",
				DisableImageGeneration: disableImgModePtr(config.DisableImageGenerationChat),
			},
			{
				APIKey:  "inherit-key",
				BaseURL: "https://codex.example.invalid/v1",
			},
		},
	}
	cfgGlobalChat := &config.Config{
		SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationChat},
		CodexKey: []config.CodexKey{
			{
				APIKey:                 "explicit-off-key",
				BaseURL:                "https://codex.example.invalid/v1",
				DisableImageGeneration: disableImgModePtr(config.DisableImageGenerationOff),
			},
		},
	}

	tests := []struct {
		name string
		cfg  *config.Config
		auth *cliproxyauth.Auth
		want config.DisableImageGenerationMode
	}{
		{
			name: "nil_cfg_and_nil_auth_defaults_off",
			cfg:  nil,
			auth: nil,
			want: config.DisableImageGenerationOff,
		},
		{
			name: "attribute_overrides_config_and_global",
			cfg:  cfgGlobalOff,
			auth: &cliproxyauth.Auth{
				Provider: "codex",
				Attributes: map[string]string{
					cliproxyauth.AttributeAPIKey: "azure-key",
					"base_url":                   "https://azure.example.invalid/openai/v1",
					cliproxyauth.AttributeCodexDisableImageGeneration: "passthrough",
				},
			},
			want: config.DisableImageGenerationPassthrough,
		},
		{
			name: "attribute_works_even_with_nil_cfg",
			cfg:  nil,
			auth: &cliproxyauth.Auth{
				Provider: "codex",
				Attributes: map[string]string{
					cliproxyauth.AttributeCodexDisableImageGeneration: "true",
				},
			},
			want: config.DisableImageGenerationAll,
		},
		{
			name: "falls_back_to_codex_key_config_when_attribute_absent",
			cfg:  cfgGlobalOff,
			auth: &cliproxyauth.Auth{
				Provider: "codex",
				Attributes: map[string]string{
					cliproxyauth.AttributeAPIKey: "azure-key",
					"base_url":                   "https://azure.example.invalid/openai/v1",
				},
			},
			want: config.DisableImageGenerationChat,
		},
		{
			name: "invalid_attribute_falls_back_to_codex_key_config",
			cfg:  cfgGlobalOff,
			auth: &cliproxyauth.Auth{
				Provider: "codex",
				Attributes: map[string]string{
					cliproxyauth.AttributeAPIKey: "azure-key",
					"base_url":                   "https://azure.example.invalid/openai/v1",
					cliproxyauth.AttributeCodexDisableImageGeneration: "bogus",
				},
			},
			want: config.DisableImageGenerationChat,
		},
		{
			name: "explicit_false_on_key_overrides_global_chat",
			cfg:  cfgGlobalChat,
			auth: &cliproxyauth.Auth{
				Provider: "codex",
				Attributes: map[string]string{
					cliproxyauth.AttributeAPIKey: "explicit-off-key",
					"base_url":                   "https://codex.example.invalid/v1",
				},
			},
			want: config.DisableImageGenerationOff,
		},
		{
			name: "codex_key_without_override_inherits_global",
			cfg:  cfgGlobalChat,
			auth: &cliproxyauth.Auth{
				Provider: "codex",
				Attributes: map[string]string{
					cliproxyauth.AttributeAPIKey: "inherit-key",
					"base_url":                   "https://codex.example.invalid/v1",
				},
			},
			want: config.DisableImageGenerationChat,
		},
		{
			name: "oauth_auth_never_matches_codex_key_even_with_matching_base_url",
			cfg:  cfgGlobalOff,
			auth: &cliproxyauth.Auth{
				Provider: "codex",
				Attributes: map[string]string{
					"base_url": "https://azure.example.invalid/openai/v1",
				},
				Metadata: map[string]any{
					"access_token": "oauth-token",
				},
			},
			want: config.DisableImageGenerationOff,
		},
		{
			name: "non_codex_provider_ignores_codex_attribute",
			cfg:  cfgGlobalOff,
			auth: &cliproxyauth.Auth{
				Provider: "xai",
				Attributes: map[string]string{
					cliproxyauth.AttributeCodexDisableImageGeneration: "chat",
				},
			},
			want: config.DisableImageGenerationOff,
		},
		{
			name: "case_sensitive_api_key_does_not_cross_match",
			cfg: &config.Config{
				SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationOff},
				CodexKey: []config.CodexKey{
					{
						APIKey:                 "sk-CaseKey",
						BaseURL:                "https://azure.example.invalid/openai/v1",
						DisableImageGeneration: disableImgModePtr(config.DisableImageGenerationChat),
					},
				},
			},
			auth: &cliproxyauth.Auth{
				Provider: "codex",
				Attributes: map[string]string{
					cliproxyauth.AttributeAPIKey: "sk-casekey",
					"base_url":                   "https://azure.example.invalid/openai/v1",
				},
			},
			want: config.DisableImageGenerationOff,
		},
		{
			name: "base_url_conflict_never_falls_back_to_api_key_only",
			cfg: &config.Config{
				SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationOff},
				CodexKey: []config.CodexKey{
					{
						APIKey:                 "shared-key",
						BaseURL:                "https://endpoint-a.example.invalid/openai/v1",
						DisableImageGeneration: disableImgModePtr(config.DisableImageGenerationChat),
					},
				},
			},
			auth: &cliproxyauth.Auth{
				Provider: "codex",
				Attributes: map[string]string{
					cliproxyauth.AttributeAPIKey: "shared-key",
					"base_url":                   "https://endpoint-b.example.invalid/openai/v1",
				},
			},
			want: config.DisableImageGenerationOff,
		},
		{
			name: "ambiguous_duplicate_key_and_base_url_falls_back_to_global",
			cfg: &config.Config{
				SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationPassthrough},
				CodexKey: []config.CodexKey{
					{
						APIKey:                 "dup-key",
						BaseURL:                "https://azure.example.invalid/openai/v1",
						DisableImageGeneration: disableImgModePtr(config.DisableImageGenerationChat),
					},
					{
						APIKey:                 "dup-key",
						BaseURL:                "https://azure.example.invalid/openai/v1",
						DisableImageGeneration: disableImgModePtr(config.DisableImageGenerationAll),
					},
				},
			},
			auth: &cliproxyauth.Auth{
				Provider: "codex",
				Attributes: map[string]string{
					cliproxyauth.AttributeAPIKey: "dup-key",
					"base_url":                   "https://azure.example.invalid/openai/v1",
				},
			},
			want: config.DisableImageGenerationPassthrough,
		},
		{
			name: "base_url_path_case_mismatch_does_not_match",
			cfg: &config.Config{
				SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationOff},
				CodexKey: []config.CodexKey{
					{
						APIKey:                 "tenant-key",
						BaseURL:                "https://proxy.example.invalid/TenantA/v1",
						DisableImageGeneration: disableImgModePtr(config.DisableImageGenerationChat),
					},
				},
			},
			auth: &cliproxyauth.Auth{
				Provider: "codex",
				Attributes: map[string]string{
					cliproxyauth.AttributeAPIKey: "tenant-key",
					"base_url":                   "https://proxy.example.invalid/tenanta/v1",
				},
			},
			want: config.DisableImageGenerationOff,
		},
		{
			name: "base_url_query_trailing_slash_mismatch_does_not_match",
			cfg: &config.Config{
				SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationOff},
				CodexKey: []config.CodexKey{
					{
						APIKey:                 "query-key",
						BaseURL:                "https://proxy.example.invalid/v1?tenant=A/",
						DisableImageGeneration: disableImgModePtr(config.DisableImageGenerationChat),
					},
				},
			},
			auth: &cliproxyauth.Auth{
				Provider: "codex",
				Attributes: map[string]string{
					cliproxyauth.AttributeAPIKey: "query-key",
					"base_url":                   "https://proxy.example.invalid/v1?tenant=A",
				},
			},
			want: config.DisableImageGenerationOff,
		},
		{
			name: "relative_base_url_query_trailing_slash_mismatch_does_not_match",
			cfg: &config.Config{
				SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationOff},
				CodexKey: []config.CodexKey{
					{
						APIKey:                 "rel-query-key",
						BaseURL:                "/v1?tenant=A/",
						DisableImageGeneration: disableImgModePtr(config.DisableImageGenerationChat),
					},
				},
			},
			auth: &cliproxyauth.Auth{
				Provider: "codex",
				Attributes: map[string]string{
					cliproxyauth.AttributeAPIKey: "rel-query-key",
					"base_url":                   "/v1?tenant=A",
				},
			},
			want: config.DisableImageGenerationOff,
		},
		{
			name: "ambiguous_key_without_base_url_falls_back_to_global_even_when_one_has_empty_base_url",
			cfg: &config.Config{
				SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationPassthrough},
				CodexKey: []config.CodexKey{
					{
						APIKey:                 "shared-no-base",
						BaseURL:                "",
						DisableImageGeneration: disableImgModePtr(config.DisableImageGenerationChat),
					},
					{
						APIKey:                 "shared-no-base",
						BaseURL:                "https://azure.example.invalid/openai/v1",
						DisableImageGeneration: disableImgModePtr(config.DisableImageGenerationAll),
					},
				},
			},
			auth: &cliproxyauth.Auth{
				Provider: "codex",
				Attributes: map[string]string{
					cliproxyauth.AttributeAPIKey: "shared-no-base",
				},
			},
			want: config.DisableImageGenerationPassthrough,
		},
		{
			name: "ambiguous_base_url_only_falls_back_to_global",
			cfg: &config.Config{
				SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationOff},
				CodexKey: []config.CodexKey{
					{
						APIKey:                 "key-1",
						BaseURL:                "https://azure.example.invalid/openai/v1",
						DisableImageGeneration: disableImgModePtr(config.DisableImageGenerationChat),
					},
					{
						APIKey:                 "key-2",
						BaseURL:                "https://azure.example.invalid/openai/v1",
						DisableImageGeneration: disableImgModePtr(config.DisableImageGenerationAll),
					},
				},
			},
			auth: &cliproxyauth.Auth{
				Provider: "codex",
				Attributes: map[string]string{
					"base_url": "https://azure.example.invalid/openai/v1",
				},
			},
			want: config.DisableImageGenerationOff,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolveCodexDisableImageGenerationMode(tc.cfg, tc.auth); got != tc.want {
				t.Fatalf("ResolveCodexDisableImageGenerationMode() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPayloadFinalizerRespectsCodexPerCredentialDisableImageGeneration(t *testing.T) {
	const withImageTool = `{"model":"gpt-5.4","tools":[{"type":"image_generation","output_format":"png"},{"type":"function","name":"lookup"}],"tool_choice":{"type":"image_generation"}}`

	t.Run("credential_chat_strips_client_image_tool_on_responses_but_keeps_on_images", func(t *testing.T) {
		cfg := &config.Config{SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationOff}}
		auth := &cliproxyauth.Auth{
			Provider: "codex",
			Attributes: map[string]string{
				cliproxyauth.AttributeAPIKey:                      "azure-key",
				cliproxyauth.AttributeCodexDisableImageGeneration: "chat",
			},
		}

		docResp := ojson.NewDocString(withImageTool)
		NewPayloadFinalizer(cfg, "codex", "gpt-5.4", "codex", "", []byte(withImageTool),
			cliproxyexecutor.Request{Model: "gpt-5.4"},
			cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.RequestPathMetadataKey: "/v1/responses"}},
			auth,
		).FinalizeDoc(docResp)
		if tools := docResp.Get("tools").Array(); len(tools) != 1 || tools[0].Get("type").String() != "function" {
			t.Fatalf("responses tools = %s, want only function tool", docResp.Get("tools").Raw)
		}
		if docResp.Get("tool_choice").Exists() {
			t.Fatalf("responses tool_choice should be removed, got %s", docResp.Get("tool_choice").Raw)
		}

		docImg := ojson.NewDocString(withImageTool)
		NewPayloadFinalizer(cfg, "codex", "gpt-5.4", "codex", "", []byte(withImageTool),
			cliproxyexecutor.Request{Model: "gpt-5.4"},
			cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.RequestPathMetadataKey: "/v1/images/generations"}},
			auth,
		).FinalizeDoc(docImg)
		if tools := docImg.Get("tools").Array(); len(tools) != 2 {
			t.Fatalf("images endpoint tools len = %d, want 2; body=%s", len(tools), docImg.String())
		}
	})

	t.Run("credential_passthrough_preserves_client_image_tool", func(t *testing.T) {
		cfg := &config.Config{SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationChat}}
		auth := &cliproxyauth.Auth{
			Provider: "codex",
			Attributes: map[string]string{
				cliproxyauth.AttributeAPIKey:                      "azure-key",
				cliproxyauth.AttributeCodexDisableImageGeneration: "passthrough",
			},
		}
		doc := ojson.NewDocString(withImageTool)
		NewPayloadFinalizer(cfg, "codex", "gpt-5.4", "codex", "", []byte(withImageTool),
			cliproxyexecutor.Request{Model: "gpt-5.4"},
			cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.RequestPathMetadataKey: "/v1/responses"}},
			auth,
		).FinalizeDoc(doc)
		if tools := doc.Get("tools").Array(); len(tools) != 2 || tools[0].Get("type").String() != "image_generation" {
			t.Fatalf("passthrough tools = %s, want image_generation preserved", doc.Get("tools").Raw)
		}
		if doc.Get("tool_choice.type").String() != "image_generation" {
			t.Fatalf("passthrough tool_choice = %s, want preserved", doc.Get("tool_choice").Raw)
		}
	})

	t.Run("credential_explicit_false_overrides_global_chat_and_allows_auto_retraction", func(t *testing.T) {
		const original = `{"model":"gpt-6-astra","input":[{"role":"user","content":"hi"}]}`
		const injected = `{"model":"gpt-6-astra","input":[{"role":"user","content":"hi"}],"tools":[{"type":"image_generation"}]}`
		cfg := &config.Config{
			SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationChat},
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "*"}},
					Params: map[string]any{"reasoning.effort": "medium"},
				}},
			},
		}
		auth := &cliproxyauth.Auth{
			Provider: "codex",
			Attributes: map[string]string{
				cliproxyauth.AttributeAPIKey:                      "codex-off",
				cliproxyauth.AttributeCodexDisableImageGeneration: "false",
			},
		}
		// Without reasoning override, image_generation stays intact even though global is chat.
		cfgNoRules := &config.Config{SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationChat}}
		docKeep := ojson.NewDocString(injected)
		NewPayloadFinalizer(cfgNoRules, "codex", "gpt-6-astra", "codex", "", []byte(original),
			cliproxyexecutor.Request{Model: "gpt-6-astra"},
			cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.RequestPathMetadataKey: "/v1/responses"}},
			auth,
		).FinalizeDoc(docKeep)
		if tools := docKeep.Get("tools").Array(); len(tools) != 1 || tools[0].Get("type").String() != "image_generation" {
			t.Fatalf("explicit false tools = %s, want image_generation kept", docKeep.Get("tools").Raw)
		}

		// With reasoning override on gpt-6-astra, untouched auto-injected tool is cleanly retracted.
		docRetract := ojson.NewDocString(injected)
		NewPayloadFinalizer(cfg, "codex", "gpt-6-astra", "codex", "", []byte(original),
			cliproxyexecutor.Request{Model: "gpt-6-astra"},
			cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.RequestPathMetadataKey: "/v1/responses"}},
			auth,
		).FinalizeDoc(docRetract)
		if docRetract.Get("tools").Exists() {
			t.Fatalf("retracted tools should be removed, got %s", docRetract.Get("tools").Raw)
		}
	})

	t.Run("nil_cfg_still_strips_image_generation_for_credential_override", func(t *testing.T) {
		for _, mode := range []string{"chat", "true"} {
			auth := &cliproxyauth.Auth{
				Provider: "codex",
				Attributes: map[string]string{
					cliproxyauth.AttributeAPIKey:                      "azure-nil-cfg",
					cliproxyauth.AttributeCodexDisableImageGeneration: mode,
				},
			}
			doc := ojson.NewDocString(withImageTool)
			NewPayloadFinalizer(nil, "codex", "gpt-5.4", "codex", "", []byte(withImageTool),
				cliproxyexecutor.Request{Model: "gpt-5.4"},
				cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.RequestPathMetadataKey: "/v1/responses"}},
				auth,
			).FinalizeDoc(doc)
			if tools := doc.Get("tools").Array(); len(tools) != 1 || tools[0].Get("type").String() != "function" {
				t.Fatalf("mode=%s nil cfg tools = %s, want only function tool", mode, doc.Get("tools").Raw)
			}
			if doc.Get("tool_choice").Exists() {
				t.Fatalf("mode=%s nil cfg tool_choice should be deleted, got %s", mode, doc.Get("tool_choice").Raw)
			}
		}
	})

	t.Run("additional_tools_and_allowed_tools_stripped_for_chat_and_true_but_preserved_for_passthrough", func(t *testing.T) {
		const mixedPayload = `{"model":"gpt-5.4","input":[{"role":"user","content":"hi"},{"type":"additional_tools","tools":[{"type":"image_generation","output_format":"png"},{"type":"function","name":"lookup"}]},{"type":"additional_tools","tools":[{"type":"image_generation"}]}],"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"image_generation"},{"type":"function","name":"lookup"}]}}`
		const onlyImageAllowedPayload = `{"model":"gpt-5.4","input":[{"role":"user","content":"hi"}],"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"image_generation"}]}}`

		for _, mode := range []string{"chat", "true"} {
			cfg := &config.Config{SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationOff}}
			auth := &cliproxyauth.Auth{
				Provider: "codex",
				Attributes: map[string]string{
					cliproxyauth.AttributeAPIKey:                      "azure-extra-tools",
					cliproxyauth.AttributeCodexDisableImageGeneration: mode,
				},
			}

			docMixed := ojson.NewDocString(mixedPayload)
			NewPayloadFinalizer(cfg, "codex", "gpt-5.4", "codex", "", []byte(mixedPayload),
				cliproxyexecutor.Request{Model: "gpt-5.4"},
				cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.RequestPathMetadataKey: "/v1/responses"}},
				auth,
			).FinalizeDoc(docMixed)

			inputItems := docMixed.Get("input").Array()
			if len(inputItems) != 2 {
				t.Fatalf("mode=%s input len = %d, want 2 (empty additional_tools removed); body=%s", mode, len(inputItems), docMixed.String())
			}
			addTools := inputItems[1].Get("tools").Array()
			if len(addTools) != 1 || addTools[0].Get("type").String() != "function" || addTools[0].Get("name").String() != "lookup" {
				t.Fatalf("mode=%s remaining additional_tools = %s, want only lookup function", mode, inputItems[1].Get("tools").Raw)
			}
			allowedTools := docMixed.Get("tool_choice.tools").Array()
			if len(allowedTools) != 1 || allowedTools[0].Get("type").String() != "function" || allowedTools[0].Get("name").String() != "lookup" {
				t.Fatalf("mode=%s remaining tool_choice.tools = %s, want only lookup function", mode, docMixed.Get("tool_choice").Raw)
			}

			docOnly := ojson.NewDocString(onlyImageAllowedPayload)
			NewPayloadFinalizer(cfg, "codex", "gpt-5.4", "codex", "", []byte(onlyImageAllowedPayload),
				cliproxyexecutor.Request{Model: "gpt-5.4"},
				cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.RequestPathMetadataKey: "/v1/responses"}},
				auth,
			).FinalizeDoc(docOnly)
			if docOnly.Get("tool_choice").Exists() {
				t.Fatalf("mode=%s empty allowed_tools should delete tool_choice; body=%s", mode, docOnly.String())
			}
		}

		// Passthrough must leave additional_tools and allowed_tools untouched.
		cfgChat := &config.Config{SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationChat}}
		ptAuth := &cliproxyauth.Auth{
			Provider: "codex",
			Attributes: map[string]string{
				cliproxyauth.AttributeAPIKey:                      "azure-pt",
				cliproxyauth.AttributeCodexDisableImageGeneration: "passthrough",
			},
		}
		docPT := ojson.NewDocString(mixedPayload)
		NewPayloadFinalizer(cfgChat, "codex", "gpt-5.4", "codex", "", []byte(mixedPayload),
			cliproxyexecutor.Request{Model: "gpt-5.4"},
			cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.RequestPathMetadataKey: "/v1/responses"}},
			ptAuth,
		).FinalizeDoc(docPT)
		if len(docPT.Get("input").Array()) != 3 {
			t.Fatalf("passthrough modified input items: %s", docPT.String())
		}
		if len(docPT.Get("input.1.tools").Array()) != 2 || docPT.Get("input.1.tools.0.type").String() != "image_generation" {
			t.Fatalf("passthrough modified additional_tools: %s", docPT.Get("input.1").Raw)
		}
		if len(docPT.Get("tool_choice.tools").Array()) != 2 || docPT.Get("tool_choice.tools.0.type").String() != "image_generation" {
			t.Fatalf("passthrough modified tool_choice.allowed_tools: %s", docPT.Get("tool_choice").Raw)
		}
	})
}
