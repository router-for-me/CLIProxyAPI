package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	compatBarePatch   = "*** Begin Patch\n*** Add File: RAW_SECRET_PATH\n+RAW_SECRET_BODY\n*** End Patch"
	compatPatchFinish = "data: " + `{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n"
	compatPatchDone   = "data: [DONE]\n\n"
)

func compatPatchDelta(index int, id, name, args string) string {
	return fmt.Sprintf(`data: {"id":"r1","choices":[{"index":0,"delta":{"tool_calls":[{"index":%d,"id":%q,"type":"function","function":{"name":%q,"arguments":%q}}]}}]}`+"\n\n", index, id, name, args)
}

func executeCompatPatch(t *testing.T, reply string, request []byte) (string, error) {
	t.Helper()
	exec, auth, _ := newApplyPatchCompatTestExecutor(t, reply)
	req := cliproxyexecutor.Request{Model: "test", Payload: request}
	opts := cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIResponse, OriginalRequest: request, Stream: strings.HasPrefix(reply, "data:")}
	if !opts.Stream {
		result, errExecute := exec.Execute(t.Context(), auth, req, opts)
		return string(result.Payload), errExecute
	}
	result, errExecuteStream := exec.ExecuteStream(t.Context(), auth, req, opts)
	if errExecuteStream != nil {
		t.Fatal(errExecuteStream)
	}
	var out strings.Builder
	var failure error
	for chunk := range result.Chunks {
		out.Write(chunk.Payload)
		if chunk.Err != nil {
			failure = chunk.Err
		}
	}
	return out.String(), failure
}

func TestOpenAICompatApplyPatchDiagnostics(t *testing.T) {
	for _, tc := range []struct{ name, args, reason, shape string }{
		{"missing", `{}`, "must contain the input field", "json_object"},
		{"non-string", `{"input":42}`, "input must be a string", "json_object"},
		{"extra", `{"input":"x","extra":"RAW_SECRET"}`, "only one input field", "json_object"},
		{"trailing", `{"input":"x"} {}`, "trailing JSON", "json_object"},
		{"invalid JSON", `{"input":"RAW_SECRET`, "invalid JSON", "json_object"},
		{"truncated patch", "*** Begin Patch\n*** Add File: RAW_SECRET\n+RAW_SECRET", "invalid bare", "raw_patch"},
		{"invalid grammar", "*** Begin Patch\n*** Add File: RAW_SECRET\nno plus\n*** End Patch", "invalid bare", "raw_patch"},
		{"mixed", compatBarePatch + `{"input":"RAW_SECRET"}`, "invalid bare", "raw_patch"},
	} {
		for mode, reply := range map[string]string{
			"stream":    compatPatchDelta(0, "c1", "apply_patch", tc.args) + compatPatchFinish + compatPatchDone,
			"nonstream": applyPatchTestChatReply(tc.args),
		} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				out, err := executeCompatPatch(t, reply, applyPatchTestRequest())
				assertCompatPatchFailure(t, out, err, tc.reason, tc.shape)
			})
		}
	}
}

func assertCompatPatchFailure(t *testing.T, out string, err error, reason, shape string) {
	t.Helper()
	assertTask6PatchError(t, err)
	if out != "" && (strings.Count(out, "event: response.failed") != 1 || strings.Contains(out, "event: response.completed") || strings.Contains(out, "event: response.custom_tool_call_input.done")) {
		t.Fatalf("invalid failure lifecycle: %s", out)
	}
	diagnostic, ok := err.(interface{ LogDiagnostic() string })
	if !ok {
		t.Fatalf("missing diagnostic on %T", err)
	}
	logText := diagnostic.LogDiagnostic()
	for _, want := range []string{"reason=", reason, "shape=" + shape, "bytes="} {
		if !strings.Contains(logText, want) {
			t.Fatalf("diagnostic missing %q: %q", want, logText)
		}
	}
	if strings.Contains(logText, "RAW_SECRET") || strings.Contains(out, "reason=") || (shape == "raw_patch" && strings.Contains(out, "RAW_SECRET")) {
		t.Fatalf("leaked diagnostic or patch: %s / %s", logText, out)
	}
}

func TestOpenAICompatApplyPatchRequiresCleanCompletion(t *testing.T) {
	first := compatPatchDelta(0, "c1", "apply_patch", compatBarePatch)
	for _, tc := range []struct{ name, reply, reason string }{
		{"EOF", first, "before protocol completion"},
		{"EOF before name", compatPatchDelta(0, "c1", "", "*** Begin Patch"), "before protocol completion"},
		{"synthetic call ID collision", strings.Replace(strings.Replace(applyPatchTestChatReply(compatBarePatch), `"id":"c1",`, "", 1), `}]},"finish_reason"`, `},{"id":"call_r1_0_0","function":{"name":"other","arguments":"{}"}}]},"finish_reason"`, 1), "call identity"},
		{"another choice finished", first + strings.Replace(compatPatchFinish, `"index":0`, `"index":1`, 1) + compatPatchDone, "incomplete"},
		{"no tool name", compatPatchDelta(0, "c1", "", compatBarePatch) + compatPatchFinish + compatPatchDone, "call identity"},
		{"duplicate call ID", first + compatPatchDelta(1, "c1", "apply_patch", compatBarePatch) + compatPatchFinish + compatPatchDone, "call identity"},
		{"duplicate nonstream ID", strings.Replace(applyPatchTestChatReply(compatBarePatch), `"tool_calls":[`, `"tool_calls":[{"id":"c1","function":{"name":"other","arguments":"{}"}},`, 1), "call identity"},
		{"missing terminator", first + compatPatchFinish, "before protocol completion"},
		{"identity conflict", first + compatPatchDelta(0, "c2", "apply_patch", "") + compatPatchDone, "conflicting apply_patch call identity"},
		{"trailing after finish", first + compatPatchFinish + compatPatchDelta(0, "c1", "apply_patch", "RAW_SECRET") + compatPatchDone, "after completion"},
		{"length", first + strings.Replace(compatPatchFinish, "tool_calls", "length", 1) + compatPatchDone, "incomplete"},
		{"filtered", strings.Replace(applyPatchTestChatReply(compatBarePatch), `"finish_reason":"tool_calls"`, `"finish_reason":"content_filter"`, 1), "incomplete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := executeCompatPatch(t, tc.reply, applyPatchTestRequest())
			assertCompatPatchFailure(t, out, err, tc.reason, "raw_patch")
		})
	}
}

func TestOpenAICompatApplyPatchAmbiguousEOF(t *testing.T) {
	request := []byte(`{"input":"edit","tools":[{"type":"custom","name":"apply_patch"},{"type":"function","name":"other"}]}`)
	_, err := executeCompatPatch(t, compatPatchDelta(0, "c1", "", "*** Begin Patch"), request)
	assertTask6PatchError(t, err)
	diagnostic := err.(interface{ LogDiagnostic() string }).LogDiagnostic()
	if !strings.Contains(diagnostic, "before protocol completion") || strings.Contains(diagnostic, "bytes=") || strings.Contains(diagnostic, "shape=empty") {
		t.Fatalf("ambiguous arguments attributed to apply_patch: %s", diagnostic)
	}
}

func TestOpenAICompatApplyPatchRejectsImpossiblePrefixImmediately(t *testing.T) {
	body := &blockingCopilotStreamBody{
		firstChunk: []byte(compatPatchDelta(0, "c1", "apply_patch", "*** Inv")),
		blocked:    make(chan struct{}), release: make(chan struct{}), closed: make(chan struct{}), lateErr: io.EOF,
	}
	defer close(body.release)
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", issue6381RoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: body, Request: req}, nil
	}))
	exec := NewOpenAICompatExecutor("custom-compat", &config.Config{})
	auth := &cliproxyauth.Auth{Provider: "custom-compat", Attributes: map[string]string{"base_url": "http://responses.test/v1", "api_key": "test"}}
	req := cliproxyexecutor.Request{Model: "test", Payload: applyPatchTestRequest()}
	result, errStream := exec.ExecuteStream(ctx, auth, req, cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIResponse, Stream: true})
	if errStream != nil {
		t.Fatal(errStream)
	}
	var out strings.Builder
	for {
		select {
		case <-body.blocked:
			t.Fatal("waited for another frame after an impossible patch prefix")
		case chunk, ok := <-result.Chunks:
			if !ok {
				t.Fatal("missing rejection")
			}
			out.Write(chunk.Payload)
			if chunk.Err != nil {
				assertCompatPatchFailure(t, out.String(), chunk.Err, "invalid bare", "other")
				return
			}
		}
	}
}

func TestOpenAICompatApplyPatchRecoversBarePatch(t *testing.T) {
	out, err := executeCompatPatch(t, applyPatchTestChatReply(compatBarePatch), applyPatchTestRequest())
	if err != nil || ojson.Get(out, "output.0.input").String() != compatBarePatch || ojson.Get(out, "output.0.type").String() != "custom_tool_call" {
		t.Fatalf("nonstream recovery: %v, %s", err, out)
	}
}

func TestOpenAICompatApplyPatchRecoversStream(t *testing.T) {
	request := []byte(`{"input":"edit","tools":[{"type":"custom","name":"apply_patch"},{"type":"function","name":"other"}]}`)
	reply := compatPatchDelta(0, "c1", "", "  *** Beg") + compatPatchDelta(1, "c2", "other", `{"x":1}`) +
		compatPatchDelta(0, "", "apply_patch", compatBarePatch[7:]+"\n") + compatPatchFinish + compatPatchDone
	out, err := executeCompatPatch(t, reply, request)
	if err != nil {
		t.Fatal(err)
	}
	var delta, done, completed string
	for _, payload := range applyPatchTestPayloads([]byte(out)) {
		event := ojson.ParseBytes(payload)
		switch event.Get("type").String() {
		case "response.custom_tool_call_input.delta":
			delta += event.Get("delta").String()
		case "response.custom_tool_call_input.done":
			done += event.Get("input").String()
		case "response.completed":
			completed += event.Get("response.output.0.input").String()
			if event.Get("response.output.0.call_id").String() != "c1" || event.Get("response.output.1.arguments").String() != `{"x":1}` {
				t.Fatalf("changed call identity or sibling arguments: %s", payload)
			}
		}
	}
	if delta != compatBarePatch || done != compatBarePatch || completed != compatBarePatch {
		t.Fatalf("unexpected recovered stream: %s", out)
	}
}
