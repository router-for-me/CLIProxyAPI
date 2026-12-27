package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	tr "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// Only Fusion rebuilds function_call item IDs. A model chosen directly keeps what Copilot returned.
func TestCopilotResponsesKeepsUpstreamItemIDs(t *testing.T) {
	const model = "claude-opus-5"
	longID := strings.Repeat("X", 424)
	call := `{"type":"function_call","id":"` + longID + `","call_id":"call_1","name":"lookup","arguments":"{}"}`
	for _, stream := range []bool{false, true} {
		upstream := `{"id":"resp_1","status":"completed","model":"` + model + `","output":[` + call + `]}`
		if stream {
			upstream = "data: " + `{"type":"response.output_item.done","output_index":0,"item":` + call + `}` + "\n\n" +
				"data: " + `{"type":"response.completed","response":` + upstream + `}` + "\n\n"
		}
		e := NewCopilotExecutor(&config.Config{})
		auth := copilotTestAuth(t, "account", model, copilot.Responses)
		ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Request: r, Body: io.NopCloser(strings.NewReader(upstream))}, nil
		}))
		req := cliproxyexecutor.Request{Model: copilot.ModelPrefix + model, Payload: []byte(`{"input":"hi"}`)}
		opts := cliproxyexecutor.Options{SourceFormat: tr.FormatOpenAIResponse, OriginalRequest: req.Payload, Stream: stream}
		var got string
		if stream {
			res, err := e.ExecuteStream(ctx, auth, req, opts)
			if err != nil {
				t.Fatal(err)
			}
			for chunk := range res.Chunks {
				if chunk.Err != nil {
					t.Fatal(chunk.Err)
				}
				got += string(chunk.Payload)
			}
		} else {
			res, err := e.Execute(ctx, auth, req, opts)
			if err != nil {
				t.Fatal(err)
			}
			got = string(res.Payload)
		}
		if !strings.Contains(got, longID) || strings.Contains(got, "fc_call_1") {
			t.Errorf("stream=%t: item ID was rebuilt: %s", stream, got)
		}
	}
}
