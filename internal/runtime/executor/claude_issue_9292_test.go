package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func issue9292OpaqueBase64Signature() string {
	// Starts with 0x86 ('h' in standard base64), matching the variable-leading-byte
	// opaque signature shape captured in issue #9292.
	raw := []byte{
		0x86, 0xed, 0x36, 0x63, 0xcf, 0x6c, 0xe2, 0x03,
		0x87, 0x78, 0x5b, 0x23, 0x52, 0x7d, 0xbe, 0x44,
		0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88,
		0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x05,
		0x42,
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func issue9292Turn1ClaudeSSE(signature string) string {
	return strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_9292_1","type":"message","role":"assistant","model":"gemini-4-neon-cc-format","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":100,"output_tokens":0}}}`,
		"",
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		"",
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":""}}`,
		"",
		`event: content_block_delta`,
		fmt.Sprintf(`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":%q}}`, signature),
		"",
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		"",
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"call_weather_1","name":"get_weather","input":{}}}`,
		"",
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"city\":\"Tokyo\"}"}}`,
		"",
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":1}`,
		"",
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"call_time_2","name":"get_time","input":{}}}`,
		"",
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"city\":\"Tokyo\"}"}}`,
		"",
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":2}`,
		"",
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"input_tokens":100,"output_tokens":42}}`,
		"",
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		"",
		"",
	}, "\n")
}

func issue9292Turn2ClaudeSSE() string {
	return strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_9292_2","type":"message","role":"assistant","model":"gemini-4-neon-cc-format","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":120,"output_tokens":0}}}`,
		"",
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		"",
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Tokyo is 18C and sunny."}}`,
		"",
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		"",
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":120,"output_tokens":12}}`,
		"",
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		"",
		"",
	}, "\n")
}

func runClaudeExecutorGeminiCall(
	t *testing.T,
	executor *ClaudeExecutor,
	auth *cliproxyauth.Auth,
	model string,
	payload []byte,
	stream bool,
	isCompat bool,
	upstreamSSE string,
) (upstreamReqBody []byte, geminiChunks [][]byte) {
	t.Helper()
	transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		var errRead error
		upstreamReqBody, errRead = io.ReadAll(req.Body)
		if errRead != nil {
			return nil, errRead
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(upstreamSSE)),
			Request:    req,
		}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
	req := cliproxyexecutor.Request{
		Model:   model,
		Payload: payload,
		Metadata: map[string]any{
			"cliproxy.resolved_api_key_model_info": &registry.ModelInfo{ID: model, IsCompat: isCompat},
		},
	}
	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatGemini,
		Stream:       stream,
	}
	if stream {
		result, errStream := executor.ExecuteStream(ctx, auth, req, opts)
		if errStream != nil {
			t.Fatalf("ExecuteStream failed: %v", errStream)
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatalf("ExecuteStream chunk error: %v", chunk.Err)
			}
			if len(chunk.Payload) > 0 {
				geminiChunks = append(geminiChunks, chunk.Payload)
			}
		}
	} else {
		resp, errExec := executor.Execute(ctx, auth, req, opts)
		if errExec != nil {
			t.Fatalf("Execute failed: %v", errExec)
		}
		geminiChunks = append(geminiChunks, resp.Payload)
	}
	return upstreamReqBody, geminiChunks
}

func TestClaudeExecutorIssue9292GeminiCompatRoundTrip(t *testing.T) {
	const model = "gemini-4-neon-cc-format"
	opaqueBase64Sig := issue9292OpaqueBase64Signature()
	turn1Req := []byte(`{
		"contents":[{"role":"user","parts":[{"text":"What is the weather in Tokyo?"}]}],
		"tools":[{"functionDeclarations":[
			{"name":"get_weather","description":"Get weather","parameters":{"type":"OBJECT","properties":{"city":{"type":"STRING"}},"required":["city"]}},
			{"name":"get_time","description":"Get time","parameters":{"type":"OBJECT","properties":{"city":{"type":"STRING"}},"required":["city"]}}
		]}],
		"generationConfig":{"thinkingConfig":{"includeThoughts":true,"thinkingLevel":"low"}}
	}`)

	auth := &cliproxyauth.Auth{
		ID:       "claude-compat-9292",
		Provider: "claude",
		Attributes: map[string]string{
			cliproxyauth.AttributeAPIKey:   "key-issue9292",
			cliproxyauth.AttributeAuthKind: cliproxyauth.AuthKindAPIKey,
			"base_url":                     "https://compat-gateway.example.com",
			"cloak_mode":                   "never",
		},
	}

	signatures := []struct {
		name            string
		upstreamSig     string
		expectWireExact bool
	}{
		{name: "opaque_standard_base64", upstreamSig: opaqueBase64Sig, expectWireExact: true},
		{name: "opaque_non_base64", upstreamSig: "opaque-gateway-token-9292", expectWireExact: false},
	}

	for _, sigCase := range signatures {
		for _, stream := range []bool{false, true} {
			modeName := "nonstream"
			if stream {
				modeName = "stream"
			}
			t.Run(sigCase.name+"/"+modeName, func(t *testing.T) {
				executor := NewClaudeExecutor(&config.Config{})
				_, chunks := runClaudeExecutorGeminiCall(t, executor, auth, model, turn1Req, stream, true, issue9292Turn1ClaudeSSE(sigCase.upstreamSig))

				var modelParts []string
				var firstFCSig string
				var secondFCSig string
				var fcCount int
				for _, chunk := range chunks {
					for _, part := range ojson.GetBytesNoCopy(chunk, "candidates.0.content.parts").Array() {
						modelParts = append(modelParts, part.Raw)
						if fc := part.Get("functionCall"); fc.Exists() {
							fcCount++
							if fcCount == 1 {
								firstFCSig = part.Get("thoughtSignature").String()
							} else if fcCount == 2 {
								secondFCSig = part.Get("thoughtSignature").String()
							}
						}
					}
				}
				if fcCount != 2 {
					t.Fatalf("functionCall count = %d, want 2; chunks=%q", fcCount, chunks)
				}
				if firstFCSig == "" {
					t.Fatalf("first functionCall missing thoughtSignature under is-compat: true; chunks=%q", chunks)
				}
				if _, errDecode := base64.StdEncoding.DecodeString(firstFCSig); errDecode != nil {
					t.Fatalf("emitted thoughtSignature %q is not valid standard base64: %v", firstFCSig, errDecode)
				}
				if sigCase.expectWireExact && firstFCSig != sigCase.upstreamSig {
					t.Fatalf("first functionCall thoughtSignature = %q, want verbatim %q", firstFCSig, sigCase.upstreamSig)
				}
				if secondFCSig != "" {
					t.Fatalf("second parallel functionCall should not receive duplicate thoughtSignature, got %q", secondFCSig)
				}

				// Turn 2: replay the exact Gemini model parts emitted in Turn 1 + functionResponses.
				turn2Req := []byte(fmt.Sprintf(`{
					"contents":[
						{"role":"user","parts":[{"text":"What is the weather in Tokyo?"}]},
						{"role":"model","parts":[%s]},
						{"role":"user","parts":[
							{"functionResponse":{"id":"call_weather_1","name":"get_weather","response":{"result":"18C sunny"}}},
							{"functionResponse":{"id":"call_time_2","name":"get_time","response":{"result":"16:00"}}}
						]}
					]
				}`, strings.Join(modelParts, ",")))

				upstreamBody, _ := runClaudeExecutorGeminiCall(t, executor, auth, model, turn2Req, stream, true, issue9292Turn2ClaudeSSE())
				assistantContent := ojson.GetBytesNoCopy(upstreamBody, "messages.1.content").Array()
				if len(assistantContent) != 3 {
					t.Fatalf("assistant content len = %d, want 3 ([thinking, tool_use, tool_use]); body=%s", len(assistantContent), upstreamBody)
				}
				if assistantContent[0].Get("type").String() != "thinking" ||
					assistantContent[0].Get("signature").String() != sigCase.upstreamSig {
					t.Fatalf("assistant content[0] = %s, want thinking with signature %q", assistantContent[0].Raw, sigCase.upstreamSig)
				}
				if assistantContent[1].Get("type").String() != "tool_use" || assistantContent[1].Get("id").String() != "call_weather_1" {
					t.Fatalf("assistant content[1] = %s, want tool_use call_weather_1", assistantContent[1].Raw)
				}
				if assistantContent[2].Get("type").String() != "tool_use" || assistantContent[2].Get("id").String() != "call_time_2" {
					t.Fatalf("assistant content[2] = %s, want tool_use call_time_2", assistantContent[2].Raw)
				}
			})
		}
	}

	t.Run("is_compat_false_keeps_default_behavior", func(t *testing.T) {
		executor := NewClaudeExecutor(&config.Config{})
		_, chunks := runClaudeExecutorGeminiCall(t, executor, auth, model, turn1Req, true, false, issue9292Turn1ClaudeSSE(opaqueBase64Sig))
		for _, chunk := range chunks {
			for _, part := range ojson.GetBytesNoCopy(chunk, "candidates.0.content.parts").Array() {
				if part.Get("thoughtSignature").Exists() {
					t.Fatalf("is-compat: false should omit unknown opaque signature, got part=%s", part.Raw)
				}
			}
		}

		turn2Req := []byte(fmt.Sprintf(`{
			"contents":[
				{"role":"user","parts":[{"text":"What is the weather in Tokyo?"}]},
				{"role":"model","parts":[
					{"thought":true,"text":"Need weather","thoughtSignature":%q},
					{"thoughtSignature":%q,"functionCall":{"id":"call_weather_1","name":"get_weather","args":{"city":"Tokyo"}}}
				]},
				{"role":"user","parts":[{"functionResponse":{"id":"call_weather_1","name":"get_weather","response":{"result":"18C"}}}]}
			]
		}`, opaqueBase64Sig, opaqueBase64Sig))
		upstreamBody, _ := runClaudeExecutorGeminiCall(t, executor, auth, model, turn2Req, true, false, issue9292Turn2ClaudeSSE())
		assistantContent := ojson.GetBytesNoCopy(upstreamBody, "messages.1.content").Array()
		if len(assistantContent) != 1 || assistantContent[0].Get("type").String() != "tool_use" {
			t.Fatalf("is-compat: false should drop thought parts and signatures, got %s", ojson.GetBytesNoCopy(upstreamBody, "messages.1.content").Raw)
		}
	})
}

func TestClaudeExecutorIssue9292GeminiCompatPayloadRulesBoundary(t *testing.T) {
	const model = "gemini-4-neon-cc-format"
	opaqueSig := issue9292OpaqueBase64Signature()
	turn2Req := []byte(fmt.Sprintf(`{
		"contents":[
			{"role":"user","parts":[{"text":"What is the weather in Tokyo?"}]},
			{"role":"model","parts":[
				{"thought":true,"text":"Need weather","thoughtSignature":%q},
				{"thoughtSignature":%q,"functionCall":{"id":"call_weather_1","name":"get_weather","args":{"city":"Tokyo"}}}
			]},
			{"role":"user","parts":[{"functionResponse":{"id":"call_weather_1","name":"get_weather","response":{"result":"18C"}}}]}
		]
	}`, opaqueSig, opaqueSig))

	auth := &cliproxyauth.Auth{
		ID:       "claude-compat-9292-payload",
		Provider: "claude",
		Attributes: map[string]string{
			cliproxyauth.AttributeAPIKey:   "key-issue9292",
			cliproxyauth.AttributeAuthKind: cliproxyauth.AuthKindAPIKey,
			"base_url":                     "https://compat-gateway.example.com",
			"cloak_mode":                   "never",
		},
	}

	for _, mode := range []string{"override", "filter"} {
		for _, stream := range []bool{false, true} {
			name := fmt.Sprintf("%s/stream=%t", mode, stream)
			t.Run(name, func(t *testing.T) {
				cfg := &config.Config{}
				models := []config.PayloadModelRule{{Name: model}}
				if mode == "override" {
					cfg.Payload.Override = []config.PayloadRule{{
						Models: models,
						Params: map[string]any{"messages.1.content.0.signature": "configured-sig"},
					}}
				} else {
					cfg.Payload.Filter = []config.PayloadFilterRule{{
						Models: models,
						Params: []string{"messages.1.content.0.signature"},
					}}
				}
				executor := NewClaudeExecutor(cfg)
				upstreamBody, _ := runClaudeExecutorGeminiCall(t, executor, auth, model, turn2Req, stream, true, issue9292Turn2ClaudeSSE())
				block := ojson.GetBytesNoCopy(upstreamBody, "messages.1.content.0")
				if block.Get("type").String() != "thinking" {
					t.Fatalf("expected thinking block at messages.1.content.0, got %s", block.Raw)
				}
				if mode == "override" {
					if got := block.Get("signature").String(); got != "configured-sig" {
						t.Fatalf("payload override signature = %q, want configured-sig; body=%s", got, upstreamBody)
					}
				} else if block.Get("signature").Exists() {
					t.Fatalf("payload filter was overwritten; block=%s", block.Raw)
				}
			})
		}
	}

	t.Run("count_tokens_local_reflects_compat_and_payload_filter", func(t *testing.T) {
		longThought := strings.Repeat("detailed reasoning step about Tokyo weather forecast ", 40)
		reqWithThought := []byte(fmt.Sprintf(`{
			"contents":[
				{"role":"user","parts":[{"text":"Weather?"}]},
				{"role":"model","parts":[
					{"thought":true,"text":%q,"thoughtSignature":%q},
					{"thoughtSignature":%q,"functionCall":{"id":"call_weather_1","name":"get_weather","args":{"city":"Tokyo"}}}
				]},
				{"role":"user","parts":[{"functionResponse":{"id":"call_weather_1","name":"get_weather","response":{"result":"18C"}}}]}
			]
		}`, longThought, opaqueSig, opaqueSig))

		compatResp, errCompat := NewClaudeExecutor(&config.Config{}).CountTokens(context.Background(), auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: reqWithThought,
			Metadata: map[string]any{
				"cliproxy.resolved_api_key_model_info": &registry.ModelInfo{ID: model, IsCompat: true},
			},
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini})
		if errCompat != nil {
			t.Fatalf("compat CountTokens failed: %v", errCompat)
		}
		nonCompatResp, errNonCompat := NewClaudeExecutor(&config.Config{}).CountTokens(context.Background(), auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: reqWithThought,
			Metadata: map[string]any{
				"cliproxy.resolved_api_key_model_info": &registry.ModelInfo{ID: model, IsCompat: false},
			},
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini})
		if errNonCompat != nil {
			t.Fatalf("non-compat CountTokens failed: %v", errNonCompat)
		}
		compatTokens := ojson.GetBytesNoCopy(compatResp.Payload, "totalTokens").Int()
		nonCompatTokens := ojson.GetBytesNoCopy(nonCompatResp.Payload, "totalTokens").Int()
		if compatTokens <= nonCompatTokens {
			t.Fatalf("compat CountTokens = %d, non-compat = %d; expected compat to include preserved thinking tokens", compatTokens, nonCompatTokens)
		}

		filterCfg := &config.Config{}
		filterCfg.Payload.Filter = []config.PayloadFilterRule{{
			Models: []config.PayloadModelRule{{Name: model}},
			Params: []string{"messages.1.content.0.thinking"},
		}}
		filteredResp, errFiltered := NewClaudeExecutor(filterCfg).CountTokens(context.Background(), auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: reqWithThought,
			Metadata: map[string]any{
				"cliproxy.resolved_api_key_model_info": &registry.ModelInfo{ID: model, IsCompat: true},
			},
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini})
		if errFiltered != nil {
			t.Fatalf("filtered CountTokens failed: %v", errFiltered)
		}
		if filteredTokens := ojson.GetBytesNoCopy(filteredResp.Payload, "totalTokens").Int(); filteredTokens >= compatTokens {
			t.Fatalf("filtered CountTokens = %d should be < unfiltered compat CountTokens = %d", filteredTokens, compatTokens)
		}
	})

	t.Run("count_tokens_upstream_payload_boundary", func(t *testing.T) {
		anthropicAuth := &cliproxyauth.Auth{
			ID:       "claude-compat-9292-anthropic-count",
			Provider: "claude",
			Attributes: map[string]string{
				cliproxyauth.AttributeAPIKey:   "sk-ant-test-9292",
				cliproxyauth.AttributeAuthKind: cliproxyauth.AuthKindAPIKey,
				"base_url":                     "https://api.anthropic.com",
				"cloak_mode":                   "never",
			},
		}
		cases := []struct {
			name     string
			isCompat bool
			mode     string
		}{
			{name: "compat_preserves_signature", isCompat: true, mode: "none"},
			{name: "compat_override", isCompat: true, mode: "override"},
			{name: "compat_filter", isCompat: true, mode: "filter"},
			{name: "noncompat_drops_thinking", isCompat: false, mode: "none"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cfg := &config.Config{}
				models := []config.PayloadModelRule{{Name: model}}
				if tc.mode == "override" {
					cfg.Payload.Override = []config.PayloadRule{{
						Models: models,
						Params: map[string]any{"messages.1.content.0.signature": "configured-sig"},
					}}
				} else if tc.mode == "filter" {
					cfg.Payload.Filter = []config.PayloadFilterRule{{
						Models: models,
						Params: []string{"messages.1.content.0.signature"},
					}}
				}
				var capturedBody []byte
				transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					var errRead error
					capturedBody, errRead = io.ReadAll(req.Body)
					if errRead != nil {
						return nil, errRead
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"input_tokens":42}`)),
						Request:    req,
					}, nil
				})
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(transport))
				_, errCount := NewClaudeExecutor(cfg).CountTokens(ctx, anthropicAuth, cliproxyexecutor.Request{
					Model:   model,
					Payload: turn2Req,
					Metadata: map[string]any{
						"cliproxy.resolved_api_key_model_info": &registry.ModelInfo{ID: model, IsCompat: tc.isCompat},
					},
				}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini})
				if errCount != nil {
					t.Fatalf("CountTokens upstream failed: %v", errCount)
				}
				block := ojson.GetBytesNoCopy(capturedBody, "messages.1.content.0")
				if !tc.isCompat {
					if block.Get("type").String() != "tool_use" {
						t.Fatalf("non-compat count_tokens should drop thinking, got %s", block.Raw)
					}
					return
				}
				if block.Get("type").String() != "thinking" {
					t.Fatalf("compat count_tokens expected thinking at messages.1.content.0, got %s", block.Raw)
				}
				switch tc.mode {
				case "none":
					if got := block.Get("signature").String(); got != opaqueSig {
						t.Fatalf("compat count_tokens signature = %q, want %q", got, opaqueSig)
					}
				case "override":
					if got := block.Get("signature").String(); got != "configured-sig" {
						t.Fatalf("count_tokens override signature = %q, want configured-sig", got)
					}
				case "filter":
					if block.Get("signature").Exists() {
						t.Fatalf("count_tokens filter was overwritten; block=%s", block.Raw)
					}
				}
			})
		}
	})
}
