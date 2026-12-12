package gemini

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestConvertGeminiRequestToAntigravity_ClaudeSynthesizesMissingToolIDs(t *testing.T) {
	inputJSON := []byte(`{
		"contents": [
			{"role": "user", "parts": [{"text": "Run printf TOOL_ID_OK and reply with the marker."}]},
			{"role": "model", "parts": [{"functionCall": {"name": "run_command", "args": {"command": "printf TOOL_ID_OK"}}}]},
			{"role": "user", "parts": [{"functionResponse": {"name": "run_command", "response": {"result": "TOOL_ID_OK"}}}]}
		]
	}`)

	output, errConvert := ConvertGeminiRequestToAntigravity("claude-sonnet-5-5-high", inputJSON, true)
	if errConvert != nil {
		t.Fatalf("ConvertGeminiRequestToAntigravity() error = %v", errConvert)
	}

	callID := ojson.GetBytesNoCopy(output, "request.contents.1.parts.0.functionCall.id")
	respID := ojson.GetBytesNoCopy(output, "request.contents.2.parts.0.functionResponse.id")
	if callID.Type != ojson.String || strings.TrimSpace(callID.Str) == "" {
		t.Fatalf("functionCall.id = (type=%v raw=%s), want non-empty string; output=%s", callID.Type, callID.Raw, string(output))
	}
	if respID.Type != ojson.String || respID.Str != callID.Str {
		t.Fatalf("functionResponse.id = (type=%v raw=%s), want %q matching functionCall.id; output=%s", respID.Type, respID.Raw, callID.Str, string(output))
	}
}

func TestEnsureAntigravityClaudeFunctionCallIDsDoc_FastPathPreservesExistingIDs(t *testing.T) {
	input := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]},{"role":"model","parts":[{"functionCall":{"id":"toolu_vrtx_01ABC","name":"read_file","args":{"path":"/etc/hostname"}}}]},{"role":"user","parts":[{"functionResponse":{"id":"toolu_vrtx_01ABC","name":"read_file","response":{"output":"host"}}}]}]}}`)
	doc := ojson.NewDoc(input)
	if changed := EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc); changed {
		t.Fatalf("expected fast-path no-op (changed=false), got true; doc=%s", doc.String())
	}
	if !bytes.Equal(doc.Bytes(), input) {
		t.Fatalf("expected byte-identical output on fast path:\ngot:  %s\nwant: %s", doc.String(), string(input))
	}
}

func TestEnsureAntigravityClaudeFunctionCallIDsDoc_SkipsNonClaudeModels(t *testing.T) {
	input := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"run","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"name":"run","response":{"output":"ok"}}}]}]}}`)
	for _, model := range []string{"gemini-3-pro-preview", "gemini-4-carbon-high", ""} {
		doc := ojson.NewDoc(input)
		if changed := EnsureAntigravityClaudeFunctionCallIDsDoc(model, doc); changed {
			t.Fatalf("model %q should not synthesize IDs, got changed=true; doc=%s", model, doc.String())
		}
		if ojson.GetBytesNoCopy(doc.Bytes(), "request.contents.0.parts.0.functionCall.id").Exists() {
			t.Fatalf("model %q unexpectedly wrote functionCall.id: %s", model, doc.String())
		}
	}
}

func TestEnsureAntigravityClaudeFunctionCallIDsDoc_AnthropicAliases(t *testing.T) {
	input := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"run","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"name":"run","response":{"output":"ok"}}}]}]}}`)
	for _, model := range []string{"claude-sonnet-5-5-high", "sonnet-5-5", "opus-5-5-high", "haiku-4-5", "fable-5", "anthropic/claude-sonnet-5-5"} {
		doc := ojson.NewDoc(input)
		if changed := EnsureAntigravityClaudeFunctionCallIDsDoc(model, doc); !changed {
			t.Fatalf("model %q expected changed=true", model)
		}
		out := doc.Bytes()
		fcID := ojson.GetBytesNoCopy(out, "request.contents.0.parts.0.functionCall.id").String()
		frID := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.functionResponse.id").String()
		if fcID == "" || fcID != frID {
			t.Fatalf("model %q got mismatched IDs call=%q resp=%q", model, fcID, frID)
		}
	}
}

func TestEnsureAntigravityClaudeFunctionCallIDsDoc_ParallelCalls(t *testing.T) {
	t.Run("distinct names out-of-order responses", func(t *testing.T) {
		input := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"tool_a","args":{}}},{"functionCall":{"name":"tool_b","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"name":"tool_b","response":{"output":"b"}}},{"functionResponse":{"name":"tool_a","response":{"output":"a"}}}]}]}}`)
		doc := ojson.NewDoc(input)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
			t.Fatal("expected changed=true")
		}
		out := doc.Bytes()
		fc0 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.0.functionCall.id").String()
		fc1 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.1.functionCall.id").String()
		fr0 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.functionResponse.id").String()
		fr1 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.1.functionResponse.id").String()
		if fc0 == "" || fc1 == "" || fc0 == fc1 {
			t.Fatalf("expected distinct non-empty call IDs, got fc0=%q fc1=%q", fc0, fc1)
		}
		if fr0 != fc1 || fr1 != fc0 {
			t.Fatalf("out-of-order responses paired wrong: calls=[%q,%q] resps=[%q,%q]", fc0, fc1, fr0, fr1)
		}
	})

	t.Run("same-name parallel calls preserve FIFO order", func(t *testing.T) {
		input := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read","args":{"p":"1"}}},{"functionCall":{"name":"read","args":{"p":"2"}}}]},{"role":"user","parts":[{"functionResponse":{"name":"read","response":{"output":"r1"}}},{"functionResponse":{"name":"read","response":{"output":"r2"}}}]}]}}`)
		doc := ojson.NewDoc(input)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
			t.Fatal("expected changed=true")
		}
		out := doc.Bytes()
		fc0 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.0.functionCall.id").String()
		fc1 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.1.functionCall.id").String()
		fr0 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.functionResponse.id").String()
		fr1 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.1.functionResponse.id").String()
		if fc0 == "" || fc1 == "" || fc0 == fc1 {
			t.Fatalf("expected distinct non-empty call IDs, got fc0=%q fc1=%q", fc0, fc1)
		}
		if fr0 != fc0 || fr1 != fc1 {
			t.Fatalf("same-name responses paired wrong: calls=[%q,%q] resps=[%q,%q]", fc0, fc1, fr0, fr1)
		}
	})
}

func TestEnsureAntigravityClaudeFunctionCallIDsDoc_PartialIDs(t *testing.T) {
	t.Run("call has ID and response omits ID", func(t *testing.T) {
		input := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"id":"toolu_existing","name":"run","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"name":"run","response":{"output":"ok"}}}]}]}}`)
		doc := ojson.NewDoc(input)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
			t.Fatal("expected changed=true")
		}
		out := doc.Bytes()
		if got := ojson.GetBytesNoCopy(out, "request.contents.0.parts.0.functionCall.id").String(); got != "toolu_existing" {
			t.Fatalf("functionCall.id = %q, want toolu_existing", got)
		}
		if got := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.functionResponse.id").String(); got != "toolu_existing" {
			t.Fatalf("functionResponse.id = %q, want toolu_existing", got)
		}
	})

	t.Run("call omits ID and response has ID reconciles onto call", func(t *testing.T) {
		input := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"run","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"id":"toolu_resp_only","name":"run","response":{"output":"ok"}}}]}]}}`)
		doc := ojson.NewDoc(input)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
			t.Fatal("expected changed=true")
		}
		out := doc.Bytes()
		if got := ojson.GetBytesNoCopy(out, "request.contents.0.parts.0.functionCall.id").String(); got != "toolu_resp_only" {
			t.Fatalf("functionCall.id = %q, want toolu_resp_only", got)
		}
		if got := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.functionResponse.id").String(); got != "toolu_resp_only" {
			t.Fatalf("functionResponse.id = %q, want toolu_resp_only", got)
		}
	})

	t.Run("same-name calls [A, B] with responses [no ID, B] reserves explicit B first", func(t *testing.T) {
		input := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"id":"id_A","name":"read","args":{"p":"1"}}},{"functionCall":{"id":"id_B","name":"read","args":{"p":"2"}}}]},{"role":"user","parts":[{"functionResponse":{"name":"read","response":{"output":"r1"}}},{"functionResponse":{"id":"id_B","name":"read","response":{"output":"r2"}}}]}]}}`)
		doc := ojson.NewDoc(input)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
			t.Fatal("expected changed=true")
		}
		out := doc.Bytes()
		if got := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.functionResponse.id").String(); got != "id_A" {
			t.Fatalf("first response id = %q, want id_A (must not duplicate id_B); out=%s", got, string(out))
		}
		if got := ojson.GetBytesNoCopy(out, "request.contents.1.parts.1.functionResponse.id").String(); got != "id_B" {
			t.Fatalf("second response id = %q, want id_B; out=%s", got, string(out))
		}
	})

	t.Run("same-name calls [no ID, B] with responses [A, no ID] pairs cleanly", func(t *testing.T) {
		input := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read","args":{"p":"1"}}},{"functionCall":{"id":"id_B","name":"read","args":{"p":"2"}}}]},{"role":"user","parts":[{"functionResponse":{"id":"id_A","name":"read","response":{"output":"r1"}}},{"functionResponse":{"name":"read","response":{"output":"r2"}}}]}]}}`)
		doc := ojson.NewDoc(input)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
			t.Fatal("expected changed=true")
		}
		out := doc.Bytes()
		if got := ojson.GetBytesNoCopy(out, "request.contents.0.parts.0.functionCall.id").String(); got != "id_A" {
			t.Fatalf("call[0].id = %q, want id_A", got)
		}
		if got := ojson.GetBytesNoCopy(out, "request.contents.0.parts.1.functionCall.id").String(); got != "id_B" {
			t.Fatalf("call[1].id = %q, want id_B", got)
		}
		if got := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.functionResponse.id").String(); got != "id_A" {
			t.Fatalf("resp[0].id = %q, want id_A", got)
		}
		if got := ojson.GetBytesNoCopy(out, "request.contents.1.parts.1.functionResponse.id").String(); got != "id_B" {
			t.Fatalf("resp[1].id = %q, want id_B", got)
		}
	})

	t.Run("response-only ID already owned by another call is not duplicated onto ID-less call", func(t *testing.T) {
		input := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"id":"dup","name":"read","args":{}}},{"functionCall":{"name":"read","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"id":"dup","name":"read","response":{"output":"1"}}},{"functionResponse":{"id":"dup","name":"read","response":{"output":"2"}}}]}]}}`)
		doc := ojson.NewDoc(input)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
			t.Fatal("expected changed=true")
		}
		out := doc.Bytes()
		fc1 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.1.functionCall.id").String()
		if fc1 == "" || fc1 == "dup" {
			t.Fatalf("call[1].id = %q, want fresh non-duplicate ID", fc1)
		}
	})

	t.Run("same-name ID-less calls with responses [no ID, B] preserve FIFO order", func(t *testing.T) {
		input := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read","args":{"path":"a"}}},{"functionCall":{"name":"read","args":{"path":"b"}}}]},{"role":"user","parts":[{"functionResponse":{"name":"read","response":{"output":"content_a"}}},{"functionResponse":{"id":"B","name":"read","response":{"output":"content_b"}}}]}]}}`)
		doc := ojson.NewDoc(input)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
			t.Fatal("expected changed=true")
		}
		out := doc.Bytes()
		fc0 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.0.functionCall.id").String()
		fc1 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.1.functionCall.id").String()
		fr0 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.functionResponse.id").String()
		fr1 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.1.functionResponse.id").String()
		if fc0 == "" || fc0 == "B" || fr0 != fc0 {
			t.Fatalf("first pair = (call=%q, resp=%q), want matching non-B synthetic ID; out=%s", fc0, fr0, string(out))
		}
		if fc1 != "B" || fr1 != "B" {
			t.Fatalf("second pair = (call=%q, resp=%q), want (B, B); out=%s", fc1, fr1, string(out))
		}
	})

	t.Run("two ID-less same-name calls with one named anonymous response and one nameless ID response", func(t *testing.T) {
		input := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read","args":{"path":"a"}}},{"functionCall":{"name":"read","args":{"path":"b"}}}]},{"role":"user","parts":[{"functionResponse":{"name":"read","response":{"output":"content_a"}}},{"functionResponse":{"id":"B","name":"","response":{"output":"content_b"}}}]}]}}`)
		doc := ojson.NewDoc(input)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
			t.Fatal("expected changed=true")
		}
		out := doc.Bytes()
		fc0 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.0.functionCall.id").String()
		fc1 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.1.functionCall.id").String()
		fr0 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.functionResponse.id").String()
		fr1 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.1.functionResponse.id").String()
		if fc0 == "" || fc0 == "B" || fr0 != fc0 {
			t.Fatalf("first pair = (call=%q, resp=%q), want matching non-B synthetic ID; out=%s", fc0, fr0, string(out))
		}
		if fc1 != "B" || fr1 != "B" {
			t.Fatalf("second pair = (call=%q, resp=%q), want (B, B); out=%s", fc1, fr1, string(out))
		}
	})

	t.Run("same-name calls [no ID, A] with responses [no ID, B] preserve full pairing without stranding explicit IDs", func(t *testing.T) {
		input := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read","args":{"path":"1"}}},{"functionCall":{"id":"A","name":"read","args":{"path":"2"}}}]},{"role":"user","parts":[{"functionResponse":{"name":"read","response":{"output":"r1"}}},{"functionResponse":{"id":"B","name":"read","response":{"output":"r2"}}}]}]}}`)
		doc := ojson.NewDoc(input)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
			t.Fatal("expected changed=true")
		}
		out := doc.Bytes()
		fc0 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.0.functionCall.id").String()
		fc1 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.1.functionCall.id").String()
		fr0 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.functionResponse.id").String()
		fr1 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.1.functionResponse.id").String()
		if fc0 != "B" || fc1 != "A" || fr0 != "A" || fr1 != "B" {
			t.Fatalf("got calls=[%q,%q] resps=[%q,%q], want calls=[B,A] resps=[A,B]; out=%s", fc0, fc1, fr0, fr1, string(out))
		}
	})

	t.Run("three same-name calls [no ID, no ID, A] with responses [no ID, no ID, B] keep FIFO where safe and preserve full pairing", func(t *testing.T) {
		input := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read","args":{"path":"1"}}},{"functionCall":{"name":"read","args":{"path":"2"}}},{"functionCall":{"id":"A","name":"read","args":{"path":"3"}}}]},{"role":"user","parts":[{"functionResponse":{"name":"read","response":{"output":"r1"}}},{"functionResponse":{"name":"read","response":{"output":"r2"}}},{"functionResponse":{"id":"B","name":"read","response":{"output":"r3"}}}]}]}}`)
		doc := ojson.NewDoc(input)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
			t.Fatal("expected changed=true")
		}
		out := doc.Bytes()
		fc0 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.0.functionCall.id").String()
		fc1 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.1.functionCall.id").String()
		fc2 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.2.functionCall.id").String()
		fr0 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.functionResponse.id").String()
		fr1 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.1.functionResponse.id").String()
		fr2 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.2.functionResponse.id").String()
		if fc0 == "" || fc0 == "A" || fc0 == "B" || fr0 != fc0 {
			t.Fatalf("first pair = (call=%q, resp=%q), want matching fresh synthetic ID; out=%s", fc0, fr0, string(out))
		}
		if fc1 != "B" || fc2 != "A" || fr1 != "A" || fr2 != "B" {
			t.Fatalf("got calls=[%q,%q,%q] resps=[%q,%q,%q], want calls=[%q,B,A] resps=[%q,A,B]; out=%s", fc0, fc1, fc2, fr0, fr1, fr2, fc0, fc0, string(out))
		}
	})

	t.Run("nameless fallback [no ID, A] with responses [no ID, B] preserves full pairing", func(t *testing.T) {
		input := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read","args":{"path":"1"}}},{"functionCall":{"id":"A","name":"read","args":{"path":"2"}}}]},{"role":"user","parts":[{"functionResponse":{"name":"","response":{"output":"r1"}}},{"functionResponse":{"id":"B","name":"","response":{"output":"r2"}}}]}]}}`)
		doc := ojson.NewDoc(input)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
			t.Fatal("expected changed=true")
		}
		out := doc.Bytes()
		fc0 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.0.functionCall.id").String()
		fc1 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.1.functionCall.id").String()
		fr0 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.functionResponse.id").String()
		fr1 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.1.functionResponse.id").String()
		if fc0 != "B" || fc1 != "A" || fr0 != "A" || fr1 != "B" {
			t.Fatalf("got calls=[%q,%q] resps=[%q,%q], want calls=[B,A] resps=[A,B]; out=%s", fc0, fc1, fr0, fr1, string(out))
		}
	})

	t.Run("same-name calls [no ID, A] with named then nameless ID-less responses preserve FIFO order", func(t *testing.T) {
		input := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read","args":{"path":"a"}}},{"functionCall":{"id":"A","name":"read","args":{"path":"b"}}}]},{"role":"user","parts":[{"functionResponse":{"name":"read","response":{"output":"content_a"}}},{"functionResponse":{"name":"","response":{"output":"content_b"}}}]}]}}`)
		doc := ojson.NewDoc(input)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
			t.Fatal("expected changed=true")
		}
		out := doc.Bytes()
		fc0 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.0.functionCall.id").String()
		fc1 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.1.functionCall.id").String()
		fr0 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.functionResponse.id").String()
		fr1 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.1.functionResponse.id").String()
		if fc0 == "" || fc0 == "A" || fr0 != fc0 {
			t.Fatalf("first pair = (call=%q, resp=%q), want matching non-A synthetic ID; out=%s", fc0, fr0, string(out))
		}
		if fc1 != "A" || fr1 != "A" {
			t.Fatalf("second pair = (call=%q, resp=%q), want (A, A); out=%s", fc1, fr1, string(out))
		}
	})

	t.Run("same-name calls [no ID, A] with named anonymous response and nameless B response preserve full pairing", func(t *testing.T) {
		input := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read","args":{"path":"a"}}},{"functionCall":{"id":"A","name":"read","args":{"path":"b"}}}]},{"role":"user","parts":[{"functionResponse":{"name":"read","response":{"output":"content_a"}}},{"functionResponse":{"id":"B","name":"","response":{"output":"content_b"}}}]}]}}`)
		doc := ojson.NewDoc(input)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
			t.Fatal("expected changed=true")
		}
		out := doc.Bytes()
		fc0 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.0.functionCall.id").String()
		fc1 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.1.functionCall.id").String()
		fr0 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.functionResponse.id").String()
		fr1 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.1.functionResponse.id").String()
		if fc0 != "B" || fc1 != "A" || fr0 != "A" || fr1 != "B" {
			t.Fatalf("got calls=[%q,%q] resps=[%q,%q], want calls=[B,A] resps=[A,B]; out=%s", fc0, fc1, fr0, fr1, string(out))
		}
	})

	t.Run("unrelated named tool with mismatched explicit IDs does not disrupt exact-name pairing", func(t *testing.T) {
		input := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"tool_a","args":{}}},{"functionCall":{"id":"B","name":"tool_b","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"name":"tool_a","response":{"output":"a"}}},{"functionResponse":{"id":"X","name":"tool_b","response":{"output":"b"}}}]}]}}`)
		doc := ojson.NewDoc(input)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
			t.Fatal("expected changed=true")
		}
		out := doc.Bytes()
		fc0 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.0.functionCall.id").String()
		fc1 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.1.functionCall.id").String()
		fr0 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.functionResponse.id").String()
		fr1 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.1.functionResponse.id").String()
		if fc0 == "" || fc0 == "B" || fc0 == "X" || fr0 != fc0 {
			t.Fatalf("tool_a pair = (call=%q, resp=%q), want matching fresh ID; out=%s", fc0, fr0, string(out))
		}
		if fc1 != "B" || fr1 != "X" {
			t.Fatalf("tool_b explicit IDs = (call=%q, resp=%q), want preserved (B, X); out=%s", fc1, fr1, string(out))
		}
	})

	t.Run("same-name calls [no ID, A] with nameless then named ID-less responses preserve FIFO order", func(t *testing.T) {
		input := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read","args":{"path":"a"}}},{"functionCall":{"id":"A","name":"read","args":{"path":"b"}}}]},{"role":"user","parts":[{"functionResponse":{"name":"","response":{"output":"content_a"}}},{"functionResponse":{"name":"read","response":{"output":"content_b"}}}]}]}}`)
		doc := ojson.NewDoc(input)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
			t.Fatal("expected changed=true")
		}
		out := doc.Bytes()
		fc0 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.0.functionCall.id").String()
		fc1 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.1.functionCall.id").String()
		fr0 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.functionResponse.id").String()
		fr1 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.1.functionResponse.id").String()
		if fc0 == "" || fc0 == "A" || fr0 != fc0 {
			t.Fatalf("first pair = (call=%q, resp=%q), want matching non-A synthetic ID; out=%s", fc0, fr0, string(out))
		}
		if fc1 != "A" || fr1 != "A" {
			t.Fatalf("second pair = (call=%q, resp=%q), want (A, A); out=%s", fc1, fr1, string(out))
		}
	})

	t.Run("same-name ID-less calls with nameless B response then named anonymous response preserve FIFO order", func(t *testing.T) {
		input := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read","args":{"path":"a"}}},{"functionCall":{"name":"read","args":{"path":"b"}}}]},{"role":"user","parts":[{"functionResponse":{"id":"B","name":"","response":{"output":"content_a"}}},{"functionResponse":{"name":"read","response":{"output":"content_b"}}}]}]}}`)
		doc := ojson.NewDoc(input)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
			t.Fatal("expected changed=true")
		}
		out := doc.Bytes()
		fc0 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.0.functionCall.id").String()
		fc1 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.1.functionCall.id").String()
		fr0 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.functionResponse.id").String()
		fr1 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.1.functionResponse.id").String()
		if fc0 != "B" || fr0 != "B" {
			t.Fatalf("first pair = (call=%q, resp=%q), want (B, B); out=%s", fc0, fr0, string(out))
		}
		if fc1 == "" || fc1 == "B" || fr1 != fc1 {
			t.Fatalf("second pair = (call=%q, resp=%q), want matching non-B synthetic ID; out=%s", fc1, fr1, string(out))
		}
	})

	t.Run("large 101-pair exchange preserves exact matching without threshold cliff", func(t *testing.T) {
		buildLargePayload := func(prefixCalls, prefixResps string) []byte {
			var callsBuf strings.Builder
			var respsBuf strings.Builder
			callsBuf.WriteString(prefixCalls)
			respsBuf.WriteString(prefixResps)
			for i := 0; i < 99; i++ {
				fmt.Fprintf(&callsBuf, `,{"functionCall":{"name":"tool_%d","args":{}}}`, i)
				fmt.Fprintf(&respsBuf, `,{"functionResponse":{"name":"tool_%d","response":{"output":"ok"}}}`, i)
			}
			return []byte(`{"request":{"contents":[{"role":"model","parts":[` + callsBuf.String() + `]},{"role":"user","parts":[` + respsBuf.String() + `]}]}}`)
		}

		// Case 1: nameless then named ID-less responses with [no ID, A] calls + 99 distinct tools.
		input1 := buildLargePayload(
			`{"functionCall":{"name":"read","args":{"path":"a"}}},{"functionCall":{"id":"A","name":"read","args":{"path":"b"}}}`,
			`{"functionResponse":{"name":"","response":{"output":"content_a"}}},{"functionResponse":{"name":"read","response":{"output":"content_b"}}}`,
		)
		doc1 := ojson.NewDoc(input1)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc1) {
			t.Fatal("expected changed=true for case 1")
		}
		out1 := doc1.Bytes()
		fc0 := ojson.GetBytesNoCopy(out1, "request.contents.0.parts.0.functionCall.id").String()
		fc1 := ojson.GetBytesNoCopy(out1, "request.contents.0.parts.1.functionCall.id").String()
		fr0 := ojson.GetBytesNoCopy(out1, "request.contents.1.parts.0.functionResponse.id").String()
		fr1 := ojson.GetBytesNoCopy(out1, "request.contents.1.parts.1.functionResponse.id").String()
		if fc0 == "" || fc0 == "A" || fr0 != fc0 || fc1 != "A" || fr1 != "A" {
			t.Fatalf("case 1 got calls=[%q,%q] resps=[%q,%q], want [synth,A] / [synth,A]", fc0, fc1, fr0, fr1)
		}

		// Case 2: [no ID, A] calls with [no ID, B] responses + 99 distinct tools.
		input2 := buildLargePayload(
			`{"functionCall":{"name":"read","args":{"path":"a"}}},{"functionCall":{"id":"A","name":"read","args":{"path":"b"}}}`,
			`{"functionResponse":{"name":"read","response":{"output":"content_a"}}},{"functionResponse":{"id":"B","name":"read","response":{"output":"content_b"}}}`,
		)
		doc2 := ojson.NewDoc(input2)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc2) {
			t.Fatal("expected changed=true for case 2")
		}
		out2 := doc2.Bytes()
		fc0 = ojson.GetBytesNoCopy(out2, "request.contents.0.parts.0.functionCall.id").String()
		fc1 = ojson.GetBytesNoCopy(out2, "request.contents.0.parts.1.functionCall.id").String()
		fr0 = ojson.GetBytesNoCopy(out2, "request.contents.1.parts.0.functionResponse.id").String()
		fr1 = ojson.GetBytesNoCopy(out2, "request.contents.1.parts.1.functionResponse.id").String()
		if fc0 != "B" || fc1 != "A" || fr0 != "A" || fr1 != "B" {
			t.Fatalf("case 2 got calls=[%q,%q] resps=[%q,%q], want [B,A] / [A,B]", fc0, fc1, fr0, fr1)
		}
	})

	t.Run("large 1000-pair repeated same-name ID-less batch preserves FIFO in linear memory", func(t *testing.T) {
		const n = 1000
		var callsBuf strings.Builder
		var respsBuf strings.Builder
		for i := 0; i < n; i++ {
			if i > 0 {
				callsBuf.WriteByte(',')
				respsBuf.WriteByte(',')
			}
			fmt.Fprintf(&callsBuf, `{"functionCall":{"name":"read","args":{"idx":%d}}}`, i)
			fmt.Fprintf(&respsBuf, `{"functionResponse":{"name":"read","response":{"idx":%d}}}`, i)
		}
		input := []byte(`{"request":{"contents":[{"role":"model","parts":[` + callsBuf.String() + `]},{"role":"user","parts":[` + respsBuf.String() + `]}]}}`)
		doc := ojson.NewDoc(input)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
			t.Fatal("expected changed=true")
		}
		out := doc.Bytes()
		seen := make(map[string]struct{}, n)
		var callIDs []string
		var respIDs []string
		ojson.GetBytesNoCopy(out, "request.contents.0.parts").ForEach(func(_, part ojson.Result) bool {
			callIDs = append(callIDs, part.Get("functionCall.id").String())
			return true
		})
		ojson.GetBytesNoCopy(out, "request.contents.1.parts").ForEach(func(_, part ojson.Result) bool {
			respIDs = append(respIDs, part.Get("functionResponse.id").String())
			return true
		})
		if len(callIDs) != n || len(respIDs) != n {
			t.Fatalf("got len(calls)=%d len(resps)=%d, want %d", len(callIDs), len(respIDs), n)
		}
		for i := 0; i < n; i++ {
			if callIDs[i] == "" || callIDs[i] != respIDs[i] {
				t.Fatalf("pair %d mismatch: call=%q resp=%q", i, callIDs[i], respIDs[i])
			}
			if _, dup := seen[callIDs[i]]; dup {
				t.Fatalf("duplicate synthetic ID %q at index %d", callIDs[i], i)
			}
			seen[callIDs[i]] = struct{}{}
		}
	})

	t.Run("duplicate explicit response IDs pick earliest best match through group node", func(t *testing.T) {
		input := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read","args":{"p":"1"}}},{"functionCall":{"name":"read","args":{"p":"2"}}}]},{"role":"user","parts":[{"functionResponse":{"name":"read","response":{"output":"1"}}},{"functionResponse":{"id":"B","name":"read","response":{"output":"2"}}},{"functionResponse":{"id":"B","name":"read","response":{"output":"3"}}}]}]}}`)
		doc := ojson.NewDoc(input)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
			t.Fatal("expected changed=true")
		}
		out := doc.Bytes()
		fc0 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.0.functionCall.id").String()
		fc1 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.1.functionCall.id").String()
		fr0 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.functionResponse.id").String()
		fr1 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.1.functionResponse.id").String()
		fr2 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.2.functionResponse.id").String()
		if fc0 == "" || fc0 == "B" || fr0 != fc0 {
			t.Fatalf("first pair = (call=%q, resp=%q), want matching non-B synthetic ID", fc0, fr0)
		}
		if fc1 != "B" || fr1 != "B" || fr2 != "B" {
			t.Fatalf("got fc1=%q fr1=%q fr2=%q, want all B", fc1, fr1, fr2)
		}
	})
}

func TestEnsureAntigravityClaudeFunctionCallIDsDoc_CollisionAvoidanceAndExchangeIsolation(t *testing.T) {
	input := []byte(`{"request":{"contents":[
		{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"first","args":{}}}]},
		{"role":"user","parts":[{"functionResponse":{"id":"call_1","name":"first","response":{"output":"1"}}}]},
		{"role":"model","parts":[{"functionCall":{"name":"abandoned","args":{}}}]},
		{"role":"user","parts":[{"text":"cancel that and run next"}]},
		{"role":"model","parts":[{"functionCall":{"name":"second","args":{}}}]},
		{"role":"user","parts":[{"functionResponse":{"name":"second","response":{"output":"2"}}},{"text":"continue"}]}
	]}}`)

	doc := ojson.NewDoc(input)
	if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
		t.Fatal("expected changed=true")
	}
	out := doc.Bytes()

	// Turn 0/1 preserved verbatim.
	if got := ojson.GetBytesNoCopy(out, "request.contents.0.parts.0.functionCall.id").String(); got != "call_1" {
		t.Fatalf("turn 0 call id = %q, want call_1", got)
	}
	// Turn 2 abandoned call gets call_2 (skipping existing call_1).
	abandonedID := ojson.GetBytesNoCopy(out, "request.contents.2.parts.0.functionCall.id").String()
	if abandonedID != "call_2" {
		t.Fatalf("abandoned call id = %q, want call_2", abandonedID)
	}
	// Turn 4/5 isolated from abandoned turn 2 -> both get call_3; sibling text preserved.
	fcID := ojson.GetBytesNoCopy(out, "request.contents.4.parts.0.functionCall.id").String()
	frID := ojson.GetBytesNoCopy(out, "request.contents.5.parts.0.functionResponse.id").String()
	if fcID != "call_3" || frID != "call_3" {
		t.Fatalf("turn 4/5 IDs = (%q, %q), want (call_3, call_3); out=%s", fcID, frID, string(out))
	}
	if got := ojson.GetBytesNoCopy(out, "request.contents.5.parts.1.text").String(); got != "continue" {
		t.Fatalf("sibling text = %q, want continue", got)
	}
}

func TestEnsureAntigravityClaudeFunctionCallIDsDoc_ConsecutiveModelCallContents(t *testing.T) {
	t.Run("consecutive model call contents pair with following responses", func(t *testing.T) {
		input := []byte(`{"request":{"contents":[
			{"role":"model","parts":[{"functionCall":{"name":"a","args":{}}}]},
			{"role":"model","parts":[{"functionCall":{"name":"b","args":{}}}]},
			{"role":"user","parts":[{"functionResponse":{"name":"a","response":{"output":"1"}}}]},
			{"role":"user","parts":[{"functionResponse":{"name":"b","response":{"output":"2"}}}]}
		]}}`)
		doc := ojson.NewDoc(input)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
			t.Fatal("expected changed=true")
		}
		out := doc.Bytes()
		fcA := ojson.GetBytesNoCopy(out, "request.contents.0.parts.0.functionCall.id").String()
		fcB := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.functionCall.id").String()
		frA := ojson.GetBytesNoCopy(out, "request.contents.2.parts.0.functionResponse.id").String()
		frB := ojson.GetBytesNoCopy(out, "request.contents.3.parts.0.functionResponse.id").String()
		if fcA == "" || fcB == "" || fcA == fcB {
			t.Fatalf("expected distinct non-empty call IDs, got fcA=%q fcB=%q", fcA, fcB)
		}
		if frA != fcA || frB != fcB {
			t.Fatalf("consecutive calls paired wrong: calls=(%q,%q) resps=(%q,%q); out=%s", fcA, fcB, frA, frB, string(out))
		}
	})

	t.Run("ConvertGeminiRequestToAntigravity pairs consecutive model call contents", func(t *testing.T) {
		input := []byte(`{"contents":[
			{"role":"user","parts":[{"text":"run both"}]},
			{"role":"model","parts":[{"functionCall":{"name":"a","args":{}}}]},
			{"role":"model","parts":[{"functionCall":{"name":"b","args":{}}}]},
			{"role":"user","parts":[{"functionResponse":{"name":"a","response":{"output":"1"}}}]},
			{"role":"user","parts":[{"functionResponse":{"name":"b","response":{"output":"2"}}}]}
		]}`)
		out, errConvert := ConvertGeminiRequestToAntigravity("claude-sonnet-5-5-high", input, true)
		if errConvert != nil {
			t.Fatalf("ConvertGeminiRequestToAntigravity() error = %v", errConvert)
		}
		fcA := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.functionCall.id").String()
		fcB := ojson.GetBytesNoCopy(out, "request.contents.2.parts.0.functionCall.id").String()
		frA := ojson.GetBytesNoCopy(out, "request.contents.3.parts.0.functionResponse.id").String()
		frB := ojson.GetBytesNoCopy(out, "request.contents.4.parts.0.functionResponse.id").String()
		if fcA == "" || fcB == "" || fcA == fcB {
			t.Fatalf("expected distinct non-empty call IDs, got fcA=%q fcB=%q; out=%s", fcA, fcB, string(out))
		}
		if frA != fcA || frB != fcB {
			t.Fatalf("consecutive calls paired wrong: calls=(%q,%q) resps=(%q,%q); out=%s", fcA, fcB, frA, frB, string(out))
		}
	})
}

func TestEnsureAntigravityClaudeFunctionCallIDsDoc_EdgeCases(t *testing.T) {
	t.Run("non-string, null, and empty IDs treated as missing while whitespace-only IDs are preserved verbatim", func(t *testing.T) {
		input := []byte(`{"request":{"contents":[
			{"role":"model","parts":[
				{"functionCall":{"id":123,"name":"t1","args":{}}},
				{"functionCall":{"id":null,"name":"t2","args":{}}},
				{"functionCall":{"id":"   ","name":"t3","args":{}}}
			]},
			{"role":"user","parts":[
				{"functionResponse":{"id":false,"name":"t1","response":{"output":"1"}}},
				{"functionResponse":{"id":"","name":"t2","response":{"output":"2"}}},
				{"functionResponse":{"name":"t3","response":{"output":"3"}}}
			]}
		]}}`)
		doc := ojson.NewDoc(input)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
			t.Fatal("expected changed=true")
		}
		out := doc.Bytes()
		for i := 0; i < 2; i++ {
			fc := ojson.GetBytesNoCopy(out, "request.contents.0.parts."+string(rune('0'+i))+".functionCall.id")
			fr := ojson.GetBytesNoCopy(out, "request.contents.1.parts."+string(rune('0'+i))+".functionResponse.id")
			if fc.Type != ojson.String || fc.Str == "" || fr.Type != ojson.String || fc.Str != fr.Str {
				t.Fatalf("pair %d invalid: fc=(%v,%q) fr=(%v,%q)", i, fc.Type, fc.Str, fr.Type, fr.Str)
			}
		}
		fc2 := ojson.GetBytesNoCopy(out, "request.contents.0.parts.2.functionCall.id")
		fr2 := ojson.GetBytesNoCopy(out, "request.contents.1.parts.2.functionResponse.id")
		if fc2.Type != ojson.String || fc2.Str != "   " || fr2.Type != ojson.String || fr2.Str != "   " {
			t.Fatalf("whitespace-only existing ID was not preserved verbatim: fc=(%v,%q) fr=(%v,%q)", fc2.Type, fc2.Str, fr2.Type, fr2.Str)
		}
	})

	t.Run("whitespace-only existing IDs on both sides stay untouched on fast path", func(t *testing.T) {
		input := []byte(`{"request":{"contents":[{"role":"model","parts":[{"functionCall":{"id":"   ","name":"t","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"id":"   ","name":"t","response":{"output":"ok"}}}]}]}}`)
		doc := ojson.NewDoc(input)
		if changed := EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc); changed {
			t.Fatalf("expected changed=false for whitespace-only non-empty string IDs, got true: %s", doc.String())
		}
		if !bytes.Equal(doc.Bytes(), input) {
			t.Fatalf("expected byte-identical output:\ngot:  %s\nwant: %s", doc.String(), string(input))
		}
	})

	t.Run("snake_case fields preserved", func(t *testing.T) {
		input := []byte(`{"request":{"contents":[
			{"role":"model","parts":[{"function_call":{"name":"run","args":{}}}]},
			{"role":"user","parts":[{"function_response":{"name":"run","response":{"output":"ok"}}}]}
		]}}`)
		doc := ojson.NewDoc(input)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
			t.Fatal("expected changed=true")
		}
		out := doc.Bytes()
		fcID := ojson.GetBytesNoCopy(out, "request.contents.0.parts.0.function_call.id").String()
		frID := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.function_response.id").String()
		if fcID != "call_1" || frID != "call_1" {
			t.Fatalf("snake_case IDs = (%q, %q), want (call_1, call_1); out=%s", fcID, frID, string(out))
		}
		if ojson.GetBytesNoCopy(out, "request.contents.0.parts.0.functionCall").Exists() {
			t.Fatalf("unexpected camelCase functionCall created: %s", string(out))
		}
	})

	t.Run("part containing both camelCase and snake_case is not double-counted", func(t *testing.T) {
		input := []byte(`{"request":{"contents":[
			{"role":"model","parts":[{"functionCall":{"name":"run","args":{}},"function_call":{"name":"run","args":{}}}]},
			{"role":"user","parts":[{"functionResponse":{"name":"run","response":{"output":"ok"}}}]}
		]}}`)
		doc := ojson.NewDoc(input)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
			t.Fatal("expected changed=true")
		}
		out := doc.Bytes()
		fcID := ojson.GetBytesNoCopy(out, "request.contents.0.parts.0.functionCall.id").String()
		frID := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.functionResponse.id").String()
		if fcID != "call_1" || frID != "call_1" {
			t.Fatalf("IDs = (%q, %q), want (call_1, call_1); out=%s", fcID, frID, string(out))
		}
	})

	t.Run("role-checked: functionCall in user turn is ignored", func(t *testing.T) {
		input := []byte(`{"request":{"contents":[
			{"role":"user","parts":[{"functionCall":{"name":"stray","args":{}}}]}
		]}}`)
		doc := ojson.NewDoc(input)
		if EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
			t.Fatalf("expected user-role functionCall to be ignored, got %s", doc.String())
		}
	})

	t.Run("orphan ID-less response gets synthetic ID", func(t *testing.T) {
		input := []byte(`{"request":{"contents":[
			{"role":"user","parts":[{"functionResponse":{"name":"orphan","response":{"output":"x"}}}]}
		]}}`)
		doc := ojson.NewDoc(input)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
			t.Fatal("expected changed=true")
		}
		if got := ojson.GetBytesNoCopy(doc.Bytes(), "request.contents.0.parts.0.functionResponse.id").String(); got != "call_1" {
			t.Fatalf("orphan response id = %q, want call_1", got)
		}
	})

	t.Run("spaced existing ID is not falsely equated to trimmed ID", func(t *testing.T) {
		input := []byte(`{"request":{"contents":[
			{"role":"model","parts":[{"functionCall":{"id":" A ","name":"read","args":{}}},{"functionCall":{"id":"A","name":"read","args":{}}}]},
			{"role":"user","parts":[{"functionResponse":{"name":"read","response":{"output":"1"}}},{"functionResponse":{"id":"A","name":"read","response":{"output":"2"}}}]}
		]}}`)
		doc := ojson.NewDoc(input)
		if !EnsureAntigravityClaudeFunctionCallIDsDoc("claude-sonnet-5-5-high", doc) {
			t.Fatal("expected changed=true")
		}
		out := doc.Bytes()
		if got := ojson.GetBytesNoCopy(out, "request.contents.1.parts.0.functionResponse.id").String(); got != " A " {
			t.Fatalf("first response id = %q, want exact %q", got, " A ")
		}
		if got := ojson.GetBytesNoCopy(out, "request.contents.1.parts.1.functionResponse.id").String(); got != "A" {
			t.Fatalf("second response id = %q, want %q", got, "A")
		}
	})
}
