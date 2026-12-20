package executor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityNonStreamAggregationDoesNotHTMLEscape(t *testing.T) {
	exec := &AntigravityExecutor{}
	body := exec.convertStreamChunksToNonStream([][]byte{
		[]byte(`{"traceId":"trace<>&","response":{"candidates":[{"content":{"parts":[{"text":"<visible>&"},{"thought":true,"text":"<thought>&"},{"text":"","thoughtSignature":"sig<>&"},{"functionCall":{"name":"tool","args":{"required":["<arg>&","<arg>&"]}}}]},"finishReason":"STOP"}]}}`),
	})
	if !ojson.ValidBytes(body) {
		t.Fatalf("invalid aggregated output: %s", body)
	}
	for _, want := range []string{"trace<>&", "<visible>&", "<thought>&", "sig<>&", `"required":["<arg>&","<arg>&"]`} {
		if !bytes.Contains(body, []byte(want)) {
			t.Errorf("output missing %q: %s", want, body)
		}
	}
}

func TestAntigravityProjectFilterProtectsUpstreamFieldsOnly(t *testing.T) {
	const base = "https://businessaicode.googleapis.com"
	exec := NewAntigravityExecutor(&config.Config{})
	auth := newIssue7882Auth("local-project-filter", base)
	for _, project := range []string{"outside-of-project", "default-cli-project", "agy-sobi-project"} {
		auth.Metadata["project_id"] = "projects/" + project
		if got := antigravityProjectIDFromAuth(auth); got != "" {
			t.Fatalf("project_id accepted %q: %q", project, got)
		}
		auth.Attributes["header:X-Goog-User-Project"] = project
		req, errBuild := exec.buildAntigravityUpstreamHTTPRequest(t.Context(), auth, base, "/v1alpha:"+antigravityAICodeGenerateMethod, false, "", "token", []byte(`{}`), antigravityRequestOptions{}, "quota-project", nil)
		if errBuild != nil {
			t.Fatal(errBuild)
		}
		if got := req.Header.Get("X-Goog-User-Project"); got != "" {
			t.Fatalf("custom upstream quota header sent a placeholder %q", got)
		}
		doc := ojson.NewDocString(`{"request":{"contents":[{"parts":[{"text":"` + project + `"}]}]}}`)
		if errValidate := validateAntigravityUpstreamProjectDoc(doc); errValidate != nil {
			t.Fatalf("project guard inspected non-project data: %v", errValidate)
		}
		_ = doc.Set("parent", "projects/"+project)
		var stop statusErr
		if errValidate := validateAntigravityUpstreamProjectDoc(doc); !errors.As(errValidate, &stop) || stop.StatusCode() != http.StatusBadRequest || !stop.IsRequestStop() {
			t.Fatalf("configured placeholder = %v, want terminal 400", errValidate)
		}
	}
}

func TestAntigravitySchemaDedupePrecedesPayloadRules(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")
	const model = "gemini-2.5-flash"
	const schemaPath = "tools.0.functionDeclarations.0.parameters"
	exec := NewAntigravityExecutor(&config.Config{
		Payload: config.PayloadConfig{Override: []config.PayloadRule{{
			Models: []config.PayloadModelRule{{Name: model, Protocol: "antigravity"}},
			Params: map[string]any{schemaPath + ".required": []string{"obj", "obj"}},
		}}},
	})
	auth := newIssue7882Auth("schema-required-payload", "https://daily-cloudcode-pa.googleapis.com")
	var wire []byte
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		var errRead error
		wire, errRead = io.ReadAll(req.Body)
		if errRead != nil {
			return nil, errRead
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`)),
		}, nil
	})
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(rt))
	_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
		Model: model,
		Payload: []byte(`{"request":{
			"contents":[{"role":"user","parts":[{"text":"{\"required\":[\"a\",\"a\"]}"}]}],
			"tools":[{"functionDeclarations":[{"name":"tool","parameters":{"type":"object","required":["obj","obj","obj"],"properties":{
				"obj":{"type":"object","properties":{"a":{"type":"string"}},"required":["a","a"]}
			}}}]}]
		}}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity})
	if errExec != nil {
		t.Fatal(errExec)
	}
	if got := ojson.GetBytesNoCopy(wire, "request."+schemaPath+".properties.obj.required").Raw; got != `["a"]` {
		t.Errorf("nested schema required = %s, want [a]; wire=%s", got, wire)
	}
	if got := ojson.GetBytesNoCopy(wire, "request."+schemaPath+".required").Raw; got != `["obj","obj"]` {
		t.Errorf("final payload override did not win: %s; wire=%s", got, wire)
	}
	if got := ojson.GetBytesNoCopy(wire, "request.contents.0.parts.0.text").String(); got != `{"required":["a","a"]}` {
		t.Errorf("conversation content changed: %q", got)
	}
}
