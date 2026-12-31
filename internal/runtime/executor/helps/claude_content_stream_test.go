package helps

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

func TestClaudeContentStreamReplayBlocks(t *testing.T) {
	events := []string{
		`{"type":"message_start"}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"call","name":"lookup","input":{}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"part ","signature":"sig-"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"key\":"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"two"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"end"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"1}"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"redacted_thinking","data":"opaque"}}`,
		`{"type":"content_block_stop","index":2}`,
		`{"type":"message_stop"}`,
	}
	const want = `[{"type":"thinking","thinking":"part two","signature":"sig-end"},{"type":"tool_use","id":"call","name":"lookup","input":{"key":1}},{"type":"redacted_thinking","data":"opaque"}]`
	for _, input := range []string{"SSE", "decoded events"} {
		t.Run(input, func(t *testing.T) {
			var stream ClaudeContentStream
			if input == "SSE" {
				wire := []byte("event: message_start\r\ndata: " + strings.Join(events, "\r\n\r\ndata: ") + "\r\n\r\ndata: [DONE]\r\n")
				stream.ObserveSSE(wire)
				clear(wire)
			} else {
				for _, event := range events {
					wire := []byte(event)
					stream.ObserveEvent(util.ParseGJSONBytesNoCopy(wire))
					clear(wire)
				}
			}
			got, ok := stream.Content()
			if !ok || string(got) != want {
				t.Fatalf("reassembled content = %s, complete = %v", got, ok)
			}
			clear(got)
			if again, ok := stream.Content(); !ok || string(again) != want {
				t.Fatal("replay content shares the returned buffer")
			}
		})
	}
}

func TestClaudeContentStreamRejectsIncompleteReplay(t *testing.T) {
	const messageStart = `{"type":"message_start"}`
	const blockStart = `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call","name":"lookup","input":{}}}`
	const blockStop = `{"type":"content_block_stop","index":0}`
	const messageStop = `{"type":"message_stop"}`
	for _, tc := range []struct {
		name          string
		events        []string
		upstreamError bool
	}{
		{"missing message start", []string{blockStart, blockStop, messageStop}, false},
		{"truncated stream", []string{messageStart, blockStart, blockStop}, false},
		{"unfinished block", []string{messageStart, blockStart, messageStop}, false},
		{"duplicate block", []string{messageStart, blockStart, blockStart, blockStop, messageStop}, false},
		{"malformed event", []string{messageStart, "{", messageStop}, false},
		{"invalid tool input", []string{messageStart, blockStart, `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{"}}`, blockStop, messageStop}, false},
		{"unknown delta", []string{messageStart, blockStart, `{"type":"content_block_delta","index":0,"delta":{"type":"future_delta"}}`, blockStop, messageStop}, false},
		{"upstream error", []string{messageStart, blockStart, `{"type":"error","error":{"type":"overloaded_error"}}`, messageStop}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stream ClaudeContentStream
			stream.ObserveSSE([]byte("data: " + strings.Join(tc.events, "\n\ndata: ") + "\n\n"))
			if got, ok := stream.Content(); ok || got != nil || stream.UpstreamError != tc.upstreamError {
				t.Fatalf("content = %s, complete = %v, upstream error = %v", got, ok, stream.UpstreamError)
			}
		})
	}
}
