package helps

import (
	"net/http"
	"strings"
	"testing"
)

func TestDetectHTTP200SoftError(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		wantOK     bool
		wantStatus int
		wantMsg    string
	}{
		{
			name:       "error object with numeric code 503",
			body:       `{"error":{"message":"overloaded","code":503}}`,
			wantOK:     true,
			wantStatus: http.StatusServiceUnavailable,
			wantMsg:    "overloaded",
		},
		{
			name:       "anthropic-style type error envelope",
			body:       `{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`,
			wantOK:     true,
			wantStatus: http.StatusBadGateway,
			wantMsg:    "busy",
		},
		{
			name:       "string error with top-level status 429",
			body:       `{"error":"rate limited","status":429}`,
			wantOK:     true,
			wantStatus: http.StatusTooManyRequests,
			wantMsg:    "rate limited",
		},
		{
			name:       "error object without status defaults to 502",
			body:       `{"error":{"type":"server_error"}}`,
			wantOK:     true,
			wantStatus: http.StatusBadGateway,
			wantMsg:    "server_error",
		},
		{
			name:       "error object with non-http code defaults to 502",
			body:       `{"error":{"code":1001,"message":"upstream failed"}}`,
			wantOK:     true,
			wantStatus: http.StatusBadGateway,
			wantMsg:    "upstream failed",
		},
		{
			name:       "normal chat completion",
			body:       `{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}`,
			wantOK:     false,
			wantStatus: 0,
		},
		{
			name:       "error null is ignored",
			body:       `{"id":"chatcmpl-1","error":null,"choices":[]}`,
			wantOK:     false,
			wantStatus: 0,
		},
		{
			name:       "empty string error is ignored",
			body:       `{"error":"   ","choices":[]}`,
			wantOK:     false,
			wantStatus: 0,
		},
		{
			name:       "empty body",
			body:       "",
			wantOK:     false,
			wantStatus: 0,
		},
		{
			name:       "invalid json",
			body:       `{"error":`,
			wantOK:     false,
			wantStatus: 0,
		},
		{
			name:       "json array",
			body:       `[{"error":{"message":"x"}}]`,
			wantOK:     false,
			wantStatus: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status, msg, ok := DetectHTTP200SoftError([]byte(tc.body))
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v (status=%d msg=%q)", ok, tc.wantOK, status, msg)
			}
			if !tc.wantOK {
				return
			}
			if status != tc.wantStatus {
				t.Fatalf("status = %d, want %d", status, tc.wantStatus)
			}
			if msg != tc.wantMsg {
				t.Fatalf("msg = %q, want %q", msg, tc.wantMsg)
			}
		})
	}
}

func TestDetectHTTP200SoftErrorTruncatesLongMessage(t *testing.T) {
	longMsg := strings.Repeat("a", maxSoftErrorSummaryBytes+50)
	body := `{"error":{"message":"` + longMsg + `","code":500}}`
	status, msg, ok := DetectHTTP200SoftError([]byte(body))
	if !ok {
		t.Fatal("expected soft error to be detected")
	}
	if status != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", status, http.StatusInternalServerError)
	}
	if len(msg) != maxSoftErrorSummaryBytes {
		t.Fatalf("len(msg) = %d, want %d", len(msg), maxSoftErrorSummaryBytes)
	}
}

func TestHasOpenAICompatContentDelta(t *testing.T) {
	tests := []struct {
		name string
		data string
		want bool
	}{
		{
			name: "delta content",
			data: `{"choices":[{"delta":{"content":"hi"}}]}`,
			want: true,
		},
		{
			name: "delta whitespace content",
			data: `{"choices":[{"delta":{"content":" "}}]}`,
			want: true,
		},
		{
			name: "delta reasoning_content",
			data: `{"choices":[{"delta":{"reasoning_content":"thinking"}}]}`,
			want: true,
		},
		{
			name: "delta reasoning",
			data: `{"choices":[{"delta":{"reasoning":"hmm"}}]}`,
			want: true,
		},
		{
			name: "delta tool_calls",
			data: `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"f"}}]}}]}`,
			want: true,
		},
		{
			name: "delta function_call",
			data: `{"choices":[{"delta":{"function_call":{"name":"fn","arguments":"{}"}}}]}`,
			want: true,
		},
		{
			name: "delta audio",
			data: `{"choices":[{"delta":{"audio":{"data":"abc"}}}]}`,
			want: true,
		},
		{
			name: "message content",
			data: `{"choices":[{"message":{"role":"assistant","content":"done"}}]}`,
			want: true,
		},
		{
			name: "output_text",
			data: `{"output_text":"ok"}`,
			want: true,
		},
		{
			name: "role-only delta",
			data: `{"choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`,
			want: false,
		},
		{
			name: "role-only delta without content",
			data: `{"choices":[{"index":0,"delta":{"role":"assistant"}}]}`,
			want: false,
		},
		{
			name: "usage-only frame",
			data: `{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`,
			want: false,
		},
		{
			name: "empty delta",
			data: `{"choices":[{"index":0,"delta":{}}]}`,
			want: false,
		},
		{
			name: "bare DONE sentinel",
			data: `[DONE]`,
			want: false,
		},
		{
			name: "empty payload",
			data: ``,
			want: false,
		},
		{
			name: "invalid json",
			data: `{"choices":[`,
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := HasOpenAICompatContentDelta([]byte(tc.data)); got != tc.want {
				t.Fatalf("HasOpenAICompatContentDelta(%s) = %v, want %v", tc.data, got, tc.want)
			}
		})
	}
}
