package credentials

import "testing"

func TestExecutionOptionsFromConfigUsesOneCompatibilityKey(t *testing.T) {
	key := map[string]any{"api-key": "private", "weight": 0, "connection-pool": map[string]any{"enabled": false}}
	group := map[string]any{
		"api-key-entries": []any{key}, "connection-pool": map[string]any{"enabled": true, "idle-conn-timeout": "30s"},
		"support-prompt-cache-key": false, "refresh_token": "private",
	}
	options, err := ExecutionOptionsFromConfig("custom", group, map[string]any{"support-prompt-cache-key": true})
	if err != nil {
		t.Fatal(err)
	}
	pool, _ := options["connection-pool"].(map[string]any)
	if pool["enabled"] != false || pool["idle-conn-timeout"] != "30s" || options["weight"] != float64(0) || options["support-prompt-cache-key"] != false {
		t.Fatal("lost explicit key override or inherited option")
	}
	if options["api-key-entries"] != nil || options["api-key"] != nil || options["refresh_token"] != nil {
		t.Fatal("exposed private configuration")
	}
	group["api-key-entries"] = []any{key, key}
	if _, errMultiple := ExecutionOptionsFromConfig("custom", group, nil); errMultiple == nil {
		t.Fatal("accepted ambiguous sibling credentials")
	}
}

func TestStripRenewalSecretsRemovesDeviceProof(t *testing.T) {
	original := map[string]any{"dpop": map[string]any{"jwk": map[string]any{"d": "private"}}, "access_token": "usable"}
	dispatch := map[string]any{"token": original}
	StripRenewalSecrets(dispatch, nil)
	bundle := dispatch["token"].(map[string]any)
	if bundle["dpop"] != nil || bundle["access_token"] != "usable" || original["dpop"] == nil {
		t.Fatal("device grant leaked or source was mutated")
	}
}

func TestReprojectExplicitFalseClearsLegacyAttributes(t *testing.T) {
	for _, tt := range []struct{ provider, field, attr string }{
		{"vertex", "stream-function-call-arguments", "stream_function_call_arguments"},
		{"vertex", "interactions", "interactions"},
		{"gemini", "allow-vertex-signatures", "allow_vertex_signatures"},
		{"claude", "rebuild-mid-system-message", "rebuild_mid_system_message"},
		{"claude", "native-tool-search", "native_tool_search"},
		{"claude", "experimental-cch-signing", "experimental_cch_signing"},
		{"codex", "alpha-search", "codex_alpha_search"},
		{"codex", "websockets", "websockets"},
		{"codex", "http-to-websockets", "http_to_websockets"},
	} {
		t.Run(tt.field, func(t *testing.T) {
			old := map[string]any{tt.field: true}
			source := map[string]any{tt.field: false}
			options, err := ExecutionOptionsFromConfig(tt.provider, source, old)
			if err != nil {
				t.Fatal(err)
			}
			attrs := map[string]string{tt.attr: "true", "other": "preserve"}
			meta := map[string]any{}
			if err := DispatchOptions(tt.provider, options, attrs, meta, nil); err != nil {
				t.Fatal(err)
			}
			if attrs[tt.attr] != "" || attrs["other"] != "preserve" || old[tt.field] != true || options[tt.field] != false {
				t.Fatalf("stale attribute or source mutation: %v", attrs)
			}
		})
	}
}
