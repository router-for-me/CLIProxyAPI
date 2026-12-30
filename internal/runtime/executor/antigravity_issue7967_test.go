package executor

import (
	"context"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestIssue7967PreservesAntigravityRequestID(t *testing.T) {
	tests := []struct {
		name      string
		model     string
		request   string
		requestID string
	}{
		{
			name:      "agent",
			model:     "gemini-3-flash",
			request:   `{"requestType":"agent","requestId":"normalized-agent","request":{"labels":{"cascade_id":"normalized-cascade","root_cascade_id":"normalized-cascade","trajectory_id":"normalized-trajectory","request_id":"normalized-request","last_step_index":"7"},"contents":[]}}`,
			requestID: "normalized-agent",
		},
		{
			name:      "image",
			model:     "gemini-3-pro-image-preview",
			request:   `{"requestType":"image_gen","requestId":"normalized-image","request":{"contents":[]}}`,
			requestID: "normalized-image",
		},
		{
			name:      "other request type",
			model:     "gemini-3-flash",
			request:   `{"requestType":"custom","requestId":"normalized-custom","request":{"contents":[]}}`,
			requestID: "normalized-custom",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc := ojson.NewDocString(tt.request)
			geminiToAntigravityDocForAuth(doc, cliproxyauth.AntigravityModelSelection{ID: tt.model}, "project", nil)
			if got := doc.Get("requestId").String(); got != tt.requestID {
				t.Fatalf("requestId = %q, want %q", got, tt.requestID)
			}
			if tt.name == "agent" {
				for key, want := range map[string]string{
					"cascade_id":      "normalized-cascade",
					"root_cascade_id": "normalized-cascade",
					"trajectory_id":   "normalized-trajectory",
					"request_id":      "normalized-request",
					"last_step_index": "7",
				} {
					if got := doc.Get("request.labels." + key).String(); got != want {
						t.Errorf("request.labels.%s = %q, want %q", key, got, want)
					}
				}
			}
		})
	}
}

func TestIssue7967NormalizesCountTokensStructuredOutputInstruction(t *testing.T) {
	model := "claude-opus-5-5-high"
	body := captureAntigravityCountTokensBody(t, &config.Config{}, t.Name(), cliproxyexecutor.Request{
		Model: model,
		Payload: []byte(`{
            "messages":[{"role":"system","content":"base rule"},{"role":"user","content":"hello"}],
            "response_format":{"type":"json_schema","json_schema":{"name":"result","schema":{"type":"object","properties":{"ok":{"type":"boolean"}}}}}
        }`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
	instruction := ojson.GetBytesNoCopy(body, "request.systemInstruction")
	if instruction.Get("role").String() != "user" {
		t.Fatalf("systemInstruction.role = %q, want user: %s", instruction.Get("role").String(), body)
	}
	parts := instruction.Get("parts").Array()
	if len(parts) != 1 || !strings.Contains(parts[0].Get("text").String(), "base rule") || !strings.Contains(parts[0].Get("text").String(), `"ok"`) {
		t.Fatalf("systemInstruction.parts not normalized: %s", instruction.Raw)
	}
}

func TestIssue7967GeneratesSlashDelimitedFallbackRequestID(t *testing.T) {
	doc := ojson.NewDocString(`{"requestType":"plan","request":{"contents":[]}}`)
	geminiToAntigravityDocForAuth(doc, cliproxyauth.AntigravityModelSelection{ID: "gemini-3-flash"}, "project", nil)

	requestID := doc.Get("requestId").String()
	if !strings.HasPrefix(requestID, "plan/") || strings.Contains(requestID, "agent-") {
		t.Fatalf("requestId = %q, want slash-delimited plan/<uuid> fallback", requestID)
	}
}

func TestIssue9391PreservesLiteralHTMLInAntigravitySystemInstructionWirePayload(t *testing.T) {
	t.Run("buildRequestForModelDoc", func(t *testing.T) {
		payload := []byte(`{
			"requestType":"agent",
			"request":{
				"systemInstruction":{"role":"user","parts":[{"text":"<identity>\nYou are Antigravity & friends.\n</identity>"}]},
				"contents":[{"role":"user","parts":[{"text":"<USER_REQUEST>\nhi & bye\n</USER_REQUEST>"}]}]
			}
		}`)
		executor := &AntigravityExecutor{}
		auth := &cliproxyauth.Auth{Metadata: map[string]any{"project_id": "project-9391"}}
		selection := cliproxyauth.AntigravityModelSelection{ID: "gemini-3-flash"}
		doc := ojson.NewDoc(payload)

		_, finalPayload, errBuild := executor.buildRequestForModelDoc(context.Background(), auth, "token", selection, doc, false, "", "https://daily-cloudcode-pa.googleapis.com")
		if errBuild != nil {
			t.Fatalf("buildRequestForModelDoc error: %v", errBuild)
		}
		if !ojson.ValidBytes(finalPayload) {
			t.Fatalf("finalPayload is invalid JSON: %s", finalPayload)
		}
		wantText := "<identity>\nYou are Antigravity & friends.\n</identity>"
		if got := ojson.GetBytesNoCopy(finalPayload, "request.systemInstruction.parts.0.text").String(); got != wantText {
			t.Fatalf("systemInstruction text = %q, want %q", got, wantText)
		}
		wire := string(finalPayload)
		for _, esc := range []string{`\u003c`, `\u003e`, `\u0026`} {
			if strings.Contains(wire, esc) {
				t.Fatalf("wire payload unexpectedly contains HTML escape %s: %s", esc, wire)
			}
		}
		for _, lit := range []string{"<identity>", "You are Antigravity & friends.", "</identity>", "<USER_REQUEST>"} {
			if !strings.Contains(wire, lit) {
				t.Fatalf("wire payload missing literal %q: %s", lit, wire)
			}
		}
	})

	t.Run("CountTokens", func(t *testing.T) {
		body := captureAntigravityCountTokensBody(t, &config.Config{}, t.Name(), cliproxyexecutor.Request{
			Model: "gemini-3-flash",
			Payload: []byte(`{
				"systemInstruction":{"role":"system","parts":[{"text":"<identity>\nFirst & main\n</identity>"},{"text":"<rules>\n1 < 2 && 3 > 2\n</rules>"}]},
				"contents":[{"role":"user","parts":[{"text":"<USER_REQUEST>\nhello\n</USER_REQUEST>"}]}]
			}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini})
		if !ojson.ValidBytes(body) {
			t.Fatalf("CountTokens body is invalid JSON: %s", body)
		}
		wantText := "<identity>\nFirst & main\n</identity>\n\n<rules>\n1 < 2 && 3 > 2\n</rules>"
		if got := ojson.GetBytesNoCopy(body, "request.systemInstruction.parts.0.text").String(); got != wantText {
			t.Fatalf("CountTokens systemInstruction text = %q, want %q", got, wantText)
		}
		wire := string(body)
		for _, esc := range []string{`\u003c`, `\u003e`, `\u0026`} {
			if strings.Contains(wire, esc) {
				t.Fatalf("CountTokens wire body unexpectedly contains HTML escape %s: %s", esc, wire)
			}
		}
		for _, lit := range []string{"<identity>", "</identity>", "<rules>", "1 < 2 && 3 > 2", "<USER_REQUEST>"} {
			if !strings.Contains(wire, lit) {
				t.Fatalf("CountTokens wire body missing literal %q: %s", lit, wire)
			}
		}
	})
}
