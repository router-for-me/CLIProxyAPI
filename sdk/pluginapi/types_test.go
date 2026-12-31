package pluginapi

import (
	"context"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
)

type compileTimePlugin struct{}

var _ ModelRegistrar = (*compileTimePlugin)(nil)
var _ ModelProvider = (*compileTimePlugin)(nil)
var _ AuthProvider = (*compileTimePlugin)(nil)
var _ FrontendAuthProvider = (*compileTimePlugin)(nil)
var _ Scheduler = (*compileTimePlugin)(nil)
var _ ModelRouter = (*compileTimePlugin)(nil)
var _ ProviderExecutor = (*compileTimePlugin)(nil)
var _ HostHTTPClient = (*compileTimePlugin)(nil)
var _ RequestTranslator = (*compileTimePlugin)(nil)
var _ RequestNormalizer = (*compileTimePlugin)(nil)
var _ ResponseTranslator = (*compileTimePlugin)(nil)
var _ ResponseNormalizer = (*compileTimePlugin)(nil)
var _ RequestInterceptor = (*compileTimePlugin)(nil)
var _ RequestLifecyclePlugin = (*compileTimePlugin)(nil)
var _ ResponseInterceptor = (*compileTimePlugin)(nil)
var _ StreamChunkInterceptor = (*compileTimePlugin)(nil)
var _ WebSocketResponseObserver = (*compileTimePlugin)(nil)
var _ CompactionProvider = (*compileTimePlugin)(nil)
var _ ThinkingApplier = (*compileTimePlugin)(nil)
var _ UsagePlugin = (*compileTimePlugin)(nil)
var _ CommandLinePlugin = (*compileTimePlugin)(nil)
var _ ManagementAPI = (*compileTimePlugin)(nil)
var _ ManagementHandler = (*compileTimePlugin)(nil)
var _ QuotaProvider = (*compileTimePlugin)(nil)

func TestMetadataConfigFieldsExposePluginSchema(t *testing.T) {
	meta := Metadata{
		Name:             "example",
		Version:          "1.0.0",
		Author:           "test",
		GitHubRepository: "https://github.com/router-for-me/CLIProxyAPI",
		Logo:             "https://example.com/logo.svg",
		ConfigFields: []ConfigField{{
			Name:        "mode",
			Type:        ConfigFieldTypeEnum,
			Default:     "safe",
			EnumValues:  []string{"safe", "fast"},
			Description: "Execution mode.",
		}},
	}
	if meta.Logo == "" || len(meta.ConfigFields) != 1 {
		t.Fatalf("metadata missing logo or config fields: %#v", meta)
	}
	if meta.ConfigFields[0].Default != "safe" {
		t.Fatalf("config field default = %#v, want safe", meta.ConfigFields[0].Default)
	}
}

func TestAuthParseResponseSupportsMultipleAuths(t *testing.T) {
	resp := AuthParseResponse{
		Handled: true,
		Auth: AuthData{
			Provider: "gemini-cli",
			ID:       "primary.json",
		},
		Auths: []AuthData{
			{Provider: "gemini-cli", ID: "primary.json"},
			{Provider: "gemini-cli", ID: "primary-project-a.json"},
		},
	}

	raw, errMarshal := json.Marshal(resp)
	if errMarshal != nil {
		t.Fatalf("Marshal() error = %v", errMarshal)
	}
	var decoded AuthParseResponse
	if errUnmarshal := json.Unmarshal(raw, &decoded); errUnmarshal != nil {
		t.Fatalf("Unmarshal() error = %v", errUnmarshal)
	}
	if !decoded.Handled || len(decoded.Auths) != 2 || decoded.Auths[1].ID != "primary-project-a.json" {
		t.Fatalf("decoded response = %#v, want two auths", decoded)
	}
	if decoded.Auth.ID != "primary.json" {
		t.Fatalf("decoded Auth.ID = %q, want primary.json", decoded.Auth.ID)
	}
}

func TestAuthLoginPollResponseSupportsMultipleAuths(t *testing.T) {
	resp := AuthLoginPollResponse{
		Status: AuthLoginStatusSuccess,
		Auth: AuthData{
			Provider: "gemini-cli",
			ID:       "primary.json",
		},
		Auths: []AuthData{
			{Provider: "gemini-cli", ID: "primary.json"},
			{Provider: "gemini-cli", ID: "primary-project-a.json"},
		},
	}

	raw, errMarshal := json.Marshal(resp)
	if errMarshal != nil {
		t.Fatalf("Marshal() error = %v", errMarshal)
	}
	var decoded AuthLoginPollResponse
	if errUnmarshal := json.Unmarshal(raw, &decoded); errUnmarshal != nil {
		t.Fatalf("Unmarshal() error = %v", errUnmarshal)
	}
	if decoded.Status != AuthLoginStatusSuccess || len(decoded.Auths) != 2 {
		t.Fatalf("decoded response = %#v, want success with two auths", decoded)
	}
}

func TestResourceRouteMenuFieldsExposeManagementUIHints(t *testing.T) {
	route := ResourceRoute{
		Path:        "/status",
		Menu:        "Example Status",
		Description: "Shows example plugin status.",
		Handler:     compileTimePlugin{},
	}
	if route.Menu == "" || route.Description == "" {
		t.Fatalf("resource route missing menu fields: %#v", route)
	}
}

func TestHostInjectedHTTPClientIsNotEncodedInPluginJSON(t *testing.T) {
	requests := []struct {
		name string
		req  any
		dst  any
	}{
		{
			name: "auth login start",
			req:  AuthLoginStartRequest{Provider: "plugin-example", HTTPClient: compileTimePlugin{}},
			dst:  &AuthLoginStartRequest{},
		},
		{
			name: "auth login poll",
			req:  AuthLoginPollRequest{Provider: "plugin-example", HTTPClient: compileTimePlugin{}},
			dst:  &AuthLoginPollRequest{},
		},
		{
			name: "auth refresh",
			req:  AuthRefreshRequest{AuthID: "auth-1", HTTPClient: compileTimePlugin{}},
			dst:  &AuthRefreshRequest{},
		},
		{
			name: "auth model",
			req:  AuthModelRequest{AuthID: "auth-1", HTTPClient: compileTimePlugin{}},
			dst:  &AuthModelRequest{},
		},
		{
			name: "executor request",
			req:  ExecutorRequest{Model: "model-1", HTTPClient: compileTimePlugin{}},
			dst:  &ExecutorRequest{},
		},
		{
			name: "executor http request",
			req:  ExecutorHTTPRequest{AuthID: "auth-1", HTTPClient: compileTimePlugin{}},
			dst:  &ExecutorHTTPRequest{},
		},
	}

	for _, tt := range requests {
		raw, errMarshal := json.Marshal(tt.req)
		if errMarshal != nil {
			t.Fatalf("%s marshal error = %v", tt.name, errMarshal)
		}
		if strings.Contains(string(raw), "HTTPClient") {
			t.Fatalf("%s JSON contains host HTTPClient: %s", tt.name, raw)
		}
		withLegacyHTTPClient := append(raw[:len(raw)-1], []byte(`,"HTTPClient":{}}`)...)
		if errUnmarshal := json.Unmarshal(withLegacyHTTPClient, tt.dst); errUnmarshal != nil {
			t.Fatalf("%s unmarshal with legacy HTTPClient object error = %v", tt.name, errUnmarshal)
		}
	}
}

func TestHostModelTypesPreserveFields(t *testing.T) {
	request := HostModelExecutionRequest{
		EntryProtocol:  "openai",
		ExitProtocol:   "claude",
		Model:          "gpt-test",
		Stream:         true,
		Body:           []byte(`{"input":"hello"}`),
		Headers:        http.Header{"X-Test": []string{"one", "two"}},
		Query:          url.Values{"alt": []string{"beta"}},
		Alt:            "chat",
		ForcedProvider: "gemini",
		AuthID:         "exact-auth-123",
		ProxyURL:       "socks5://127.0.0.1:1080",
		Path:           "/v1/messages",
		CallerScope:    "opaque-caller-scope-123",
	}
	rawRequest, errMarshalRequest := json.Marshal(request)
	if errMarshalRequest != nil {
		t.Fatalf("marshal HostModelExecutionRequest: %v", errMarshalRequest)
	}
	requestJSON := string(rawRequest)
	for _, field := range []string{"entry_protocol", "exit_protocol", "model", "stream", "body", "headers", "query", "alt", "forced_provider", "auth_id", "proxy_url", "path", "caller_scope"} {
		if !strings.Contains(requestJSON, `"`+field+`"`) {
			t.Fatalf("HostModelExecutionRequest JSON missing field %q: %s", field, requestJSON)
		}
	}
	var decodedRequest HostModelExecutionRequest
	if errUnmarshalRequest := json.Unmarshal(rawRequest, &decodedRequest); errUnmarshalRequest != nil {
		t.Fatalf("unmarshal HostModelExecutionRequest: %v", errUnmarshalRequest)
	}
	if decodedRequest.EntryProtocol != request.EntryProtocol ||
		decodedRequest.ExitProtocol != request.ExitProtocol ||
		decodedRequest.Model != request.Model ||
		decodedRequest.Stream != request.Stream ||
		string(decodedRequest.Body) != string(request.Body) ||
		decodedRequest.Headers.Get("X-Test") != "one" ||
		decodedRequest.Query.Get("alt") != "beta" ||
		decodedRequest.Alt != request.Alt ||
		decodedRequest.ForcedProvider != request.ForcedProvider ||
		decodedRequest.AuthID != request.AuthID ||
		decodedRequest.ProxyURL != request.ProxyURL ||
		decodedRequest.Path != request.Path ||
		decodedRequest.CallerScope != request.CallerScope {
		t.Fatalf("HostModelExecutionRequest round trip = %#v", decodedRequest)
	}
	if got := decodedRequest.Headers.Values("X-Test"); len(got) != 2 || got[1] != "two" {
		t.Fatalf("HostModelExecutionRequest headers = %#v", decodedRequest.Headers)
	}

	response := HostModelExecutionResponse{
		StatusCode: http.StatusAccepted,
		Headers:    http.Header{"Content-Type": []string{"application/json"}},
		Body:       []byte(`{"ok":true}`),
	}
	rawResponse, errMarshalResponse := json.Marshal(response)
	if errMarshalResponse != nil {
		t.Fatalf("marshal HostModelExecutionResponse: %v", errMarshalResponse)
	}
	responseJSON := string(rawResponse)
	for _, field := range []string{"status_code", "headers", "body"} {
		if !strings.Contains(responseJSON, `"`+field+`"`) {
			t.Fatalf("HostModelExecutionResponse JSON missing field %q: %s", field, responseJSON)
		}
	}
	var decodedResponse HostModelExecutionResponse
	if errUnmarshalResponse := json.Unmarshal(rawResponse, &decodedResponse); errUnmarshalResponse != nil {
		t.Fatalf("unmarshal HostModelExecutionResponse: %v", errUnmarshalResponse)
	}
	if decodedResponse.StatusCode != response.StatusCode ||
		decodedResponse.Headers.Get("Content-Type") != "application/json" ||
		string(decodedResponse.Body) != string(response.Body) {
		t.Fatalf("HostModelExecutionResponse round trip = %#v", decodedResponse)
	}

	streamResponse := HostModelStreamResponse{
		StatusCode: http.StatusOK,
		Headers:    http.Header{"Content-Type": []string{"text/event-stream"}},
		StreamID:   "stream-1",
	}
	rawStreamResponse, errMarshalStreamResponse := json.Marshal(streamResponse)
	if errMarshalStreamResponse != nil {
		t.Fatalf("marshal HostModelStreamResponse: %v", errMarshalStreamResponse)
	}
	streamResponseJSON := string(rawStreamResponse)
	for _, field := range []string{"status_code", "headers", "stream_id"} {
		if !strings.Contains(streamResponseJSON, `"`+field+`"`) {
			t.Fatalf("HostModelStreamResponse JSON missing field %q: %s", field, streamResponseJSON)
		}
	}
	var decodedStreamResponse HostModelStreamResponse
	if errUnmarshalStreamResponse := json.Unmarshal(rawStreamResponse, &decodedStreamResponse); errUnmarshalStreamResponse != nil {
		t.Fatalf("unmarshal HostModelStreamResponse: %v", errUnmarshalStreamResponse)
	}
	if decodedStreamResponse.StatusCode != streamResponse.StatusCode ||
		decodedStreamResponse.Headers.Get("Content-Type") != "text/event-stream" ||
		decodedStreamResponse.StreamID != streamResponse.StreamID {
		t.Fatalf("HostModelStreamResponse round trip = %#v", decodedStreamResponse)
	}

	readRequest := HostModelStreamReadRequest{StreamID: "stream-1"}
	rawReadRequest, errMarshalReadRequest := json.Marshal(readRequest)
	if errMarshalReadRequest != nil {
		t.Fatalf("marshal HostModelStreamReadRequest: %v", errMarshalReadRequest)
	}
	if !strings.Contains(string(rawReadRequest), `"stream_id"`) {
		t.Fatalf("HostModelStreamReadRequest JSON missing stream_id: %s", rawReadRequest)
	}
	var decodedReadRequest HostModelStreamReadRequest
	if errUnmarshalReadRequest := json.Unmarshal(rawReadRequest, &decodedReadRequest); errUnmarshalReadRequest != nil {
		t.Fatalf("unmarshal HostModelStreamReadRequest: %v", errUnmarshalReadRequest)
	}
	if decodedReadRequest.StreamID != readRequest.StreamID {
		t.Fatalf("HostModelStreamReadRequest round trip = %#v", decodedReadRequest)
	}

	readResponse := HostModelStreamReadResponse{
		Payload: []byte("data: test\n\n"),
		Error:   "temporary stream error",
		Done:    true,
	}
	rawReadResponse, errMarshalReadResponse := json.Marshal(readResponse)
	if errMarshalReadResponse != nil {
		t.Fatalf("marshal HostModelStreamReadResponse: %v", errMarshalReadResponse)
	}
	readResponseJSON := string(rawReadResponse)
	for _, field := range []string{"payload", "error", "done"} {
		if !strings.Contains(readResponseJSON, `"`+field+`"`) {
			t.Fatalf("HostModelStreamReadResponse JSON missing field %q: %s", field, readResponseJSON)
		}
	}
	var decodedReadResponse HostModelStreamReadResponse
	if errUnmarshalReadResponse := json.Unmarshal(rawReadResponse, &decodedReadResponse); errUnmarshalReadResponse != nil {
		t.Fatalf("unmarshal HostModelStreamReadResponse: %v", errUnmarshalReadResponse)
	}
	if string(decodedReadResponse.Payload) != string(readResponse.Payload) ||
		decodedReadResponse.Error != readResponse.Error ||
		decodedReadResponse.Done != readResponse.Done {
		t.Fatalf("HostModelStreamReadResponse round trip = %#v", decodedReadResponse)
	}

	closeRequest := HostModelStreamCloseRequest{StreamID: "stream-1"}
	rawCloseRequest, errMarshalCloseRequest := json.Marshal(closeRequest)
	if errMarshalCloseRequest != nil {
		t.Fatalf("marshal HostModelStreamCloseRequest: %v", errMarshalCloseRequest)
	}
	if !strings.Contains(string(rawCloseRequest), `"stream_id"`) {
		t.Fatalf("HostModelStreamCloseRequest JSON missing stream_id: %s", rawCloseRequest)
	}
	var decodedCloseRequest HostModelStreamCloseRequest
	if errUnmarshalCloseRequest := json.Unmarshal(rawCloseRequest, &decodedCloseRequest); errUnmarshalCloseRequest != nil {
		t.Fatalf("unmarshal HostModelStreamCloseRequest: %v", errUnmarshalCloseRequest)
	}
	if decodedCloseRequest.StreamID != closeRequest.StreamID {
		t.Fatalf("HostModelStreamCloseRequest round trip = %#v", decodedCloseRequest)
	}
}

func TestSchedulerTypesExposeRoutingFields(t *testing.T) {
	request := SchedulerPickRequest{
		Plugin:    Metadata{Name: "scheduler-plugin"},
		Provider:  "openai",
		Providers: []string{"openai", "gemini"},
		Model:     "gpt-test",
		Stream:    true,
		Options: SchedulerOptions{
			Headers:  map[string][]string{"X-Test": []string{"1"}},
			Metadata: map[string]any{"tenant": "demo"},
		},
		Candidates: []SchedulerAuthCandidate{{
			ID:         "auth-1",
			Provider:   "openai",
			Priority:   10,
			Status:     "ready",
			Attributes: map[string]string{"region": "us"},
			Metadata:   map[string]any{"load": float64(0.5)},
		}},
	}
	response := SchedulerPickResponse{
		AuthID:          request.Candidates[0].ID,
		DelegateBuiltin: SchedulerBuiltinRoundRobin,
		Handled:         true,
		Reject:          false,
		RejectCode:      "",
		RejectReason:    "",
	}

	if request.Plugin.Name != "scheduler-plugin" {
		t.Fatalf("Plugin.Name = %q", request.Plugin.Name)
	}
	if request.Provider != "openai" {
		t.Fatalf("Provider = %q", request.Provider)
	}
	if len(request.Providers) != 2 || request.Providers[1] != "gemini" {
		t.Fatalf("Providers = %#v", request.Providers)
	}
	if request.Model != "gpt-test" {
		t.Fatalf("Model = %q", request.Model)
	}
	if !request.Stream {
		t.Fatalf("Stream = %v", request.Stream)
	}
	if got := request.Options.Headers["X-Test"]; len(got) != 1 || got[0] != "1" {
		t.Fatalf("Options.Headers = %#v", request.Options.Headers)
	}
	if request.Options.Metadata["tenant"] != "demo" {
		t.Fatalf("Options.Metadata = %#v", request.Options.Metadata)
	}
	if len(request.Candidates) != 1 {
		t.Fatalf("Candidates = %#v", request.Candidates)
	}
	candidate := request.Candidates[0]
	if candidate.ID != "auth-1" || candidate.Provider != "openai" || candidate.Priority != 10 || candidate.Status != "ready" {
		t.Fatalf("Candidate = %#v", candidate)
	}
	if candidate.Attributes["region"] != "us" {
		t.Fatalf("Candidate.Attributes = %#v", candidate.Attributes)
	}
	if candidate.Metadata["load"] != float64(0.5) {
		t.Fatalf("Candidate.Metadata = %#v", candidate.Metadata)
	}
	if response.AuthID != "auth-1" || response.DelegateBuiltin != SchedulerBuiltinRoundRobin || !response.Handled {
		t.Fatalf("SchedulerPickResponse = %#v", response)
	}

	rejectedResponse := SchedulerPickResponse{
		Handled:      true,
		Reject:       true,
		RejectCode:   "policy_violation",
		RejectReason: "all candidates exceed usage quota",
	}
	if !rejectedResponse.Reject || rejectedResponse.RejectCode != "policy_violation" || rejectedResponse.RejectReason != "all candidates exceed usage quota" {
		t.Fatalf("rejectedResponse = %#v", rejectedResponse)
	}
}

func TestSchedulerPickResponseUnmarshalJSONCompatibility(t *testing.T) {
	tests := []struct {
		name         string
		payload      string
		wantAuthID   string
		wantDelegate string
		wantHandled  bool
		wantReject   bool
		wantCode     string
		wantReason   string
		wantExclude  []string
	}{
		{
			name:         "legacy pascal case auth id",
			payload:      `{"AuthID":"auth-legacy","DelegateBuiltin":"","Handled":true}`,
			wantAuthID:   "auth-legacy",
			wantDelegate: "",
			wantHandled:  true,
			wantReject:   false,
		},
		{
			name:         "legacy pascal case delegate",
			payload:      `{"AuthID":"","DelegateBuiltin":"round-robin","Handled":true}`,
			wantAuthID:   "",
			wantDelegate: "round-robin",
			wantHandled:  true,
			wantReject:   false,
		},
		{
			name:         "snake case auth id",
			payload:      `{"auth_id":"auth-snake","delegate_builtin":"","handled":true}`,
			wantAuthID:   "auth-snake",
			wantDelegate: "",
			wantHandled:  true,
			wantReject:   false,
		},
		{
			name:         "snake case delegate",
			payload:      `{"auth_id":"","delegate_builtin":"fill-first","handled":true}`,
			wantAuthID:   "",
			wantDelegate: "fill-first",
			wantHandled:  true,
			wantReject:   false,
		},
		{
			name:        "snake case terminal rejection",
			payload:     `{"handled":true,"reject":true,"reject_code":"quota_exceeded","reject_reason":"quota exhausted"}`,
			wantHandled: true,
			wantReject:  true,
			wantCode:    "quota_exceeded",
			wantReason:  "quota exhausted",
		},
		{
			name:        "pascal case terminal rejection",
			payload:     `{"Handled":true,"Reject":true,"RejectCode":"policy_violation","RejectReason":"blocked by policy"}`,
			wantHandled: true,
			wantReject:  true,
			wantCode:    "policy_violation",
			wantReason:  "blocked by policy",
		},
		{
			name:        "pascal case exclude candidates unhandled",
			payload:     `{"Handled":false,"ExcludeCandidates":["ag-1","ag-2"]}`,
			wantHandled: false,
			wantExclude: []string{"ag-1", "ag-2"},
		},
		{
			name:         "snake case exclude candidates with delegate",
			payload:      `{"handled":true,"delegate_builtin":"round-robin","exclude_candidates":["ag-1","ag-3"]}`,
			wantHandled:  true,
			wantDelegate: "round-robin",
			wantExclude:  []string{"ag-1", "ag-3"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var resp SchedulerPickResponse
			if errUnmarshal := json.Unmarshal([]byte(tc.payload), &resp); errUnmarshal != nil {
				t.Fatalf("json.Unmarshal() error = %v", errUnmarshal)
			}
			if resp.AuthID != tc.wantAuthID {
				t.Fatalf("AuthID = %q, want %q", resp.AuthID, tc.wantAuthID)
			}
			if resp.DelegateBuiltin != tc.wantDelegate {
				t.Fatalf("DelegateBuiltin = %q, want %q", resp.DelegateBuiltin, tc.wantDelegate)
			}
			if resp.Handled != tc.wantHandled {
				t.Fatalf("Handled = %v, want %v", resp.Handled, tc.wantHandled)
			}
			if resp.Reject != tc.wantReject {
				t.Fatalf("Reject = %v, want %v", resp.Reject, tc.wantReject)
			}
			if resp.RejectCode != tc.wantCode {
				t.Fatalf("RejectCode = %q, want %q", resp.RejectCode, tc.wantCode)
			}
			if resp.RejectReason != tc.wantReason {
				t.Fatalf("RejectReason = %q, want %q", resp.RejectReason, tc.wantReason)
			}
			if !slices.Equal(resp.ExcludeCandidates, tc.wantExclude) {
				t.Fatalf("ExcludeCandidates = %v, want %v", resp.ExcludeCandidates, tc.wantExclude)
			}
		})
	}
}

func TestSchedulerPickResponseUnmarshalJSONOverwritesExistingFields(t *testing.T) {
	// Verify that explicit false, empty string, or empty slice in incoming JSON correctly overwrites pre-existing values.
	resp := SchedulerPickResponse{
		AuthID:            "old-auth",
		DelegateBuiltin:   "old-delegate",
		Handled:           true,
		Reject:            true,
		RejectCode:        "old-code",
		RejectReason:      "old-reason",
		ExcludeCandidates: []string{"old-excluded"},
	}

	payload := `{"handled":false,"reject":false,"auth_id":"","delegate_builtin":"","reject_code":"","reject_reason":"","exclude_candidates":[]}`
	if errUnmarshal := json.Unmarshal([]byte(payload), &resp); errUnmarshal != nil {
		t.Fatalf("json.Unmarshal() error = %v", errUnmarshal)
	}

	if resp.Handled {
		t.Fatalf("Handled = %v, want false", resp.Handled)
	}
	if resp.Reject {
		t.Fatalf("Reject = %v, want false", resp.Reject)
	}
	if resp.AuthID != "" {
		t.Fatalf("AuthID = %q, want empty", resp.AuthID)
	}
	if resp.DelegateBuiltin != "" {
		t.Fatalf("DelegateBuiltin = %q, want empty", resp.DelegateBuiltin)
	}
	if resp.RejectCode != "" {
		t.Fatalf("RejectCode = %q, want empty", resp.RejectCode)
	}
	if resp.RejectReason != "" {
		t.Fatalf("RejectReason = %q, want empty", resp.RejectReason)
	}
	if len(resp.ExcludeCandidates) != 0 {
		t.Fatalf("ExcludeCandidates = %v, want empty", resp.ExcludeCandidates)
	}

	// Verify that explicit null in incoming JSON clears existing ExcludeCandidates.
	respNull := SchedulerPickResponse{
		ExcludeCandidates: []string{"old-excluded"},
	}
	if errUnmarshal := json.Unmarshal([]byte(`{"exclude_candidates":null}`), &respNull); errUnmarshal != nil {
		t.Fatalf("json.Unmarshal(null) error = %v", errUnmarshal)
	}
	if len(respNull.ExcludeCandidates) != 0 {
		t.Fatalf("ExcludeCandidates after null = %v, want empty", respNull.ExcludeCandidates)
	}

	// Verify that omitting fields in incoming JSON leaves existing fields intact.
	resp2 := SchedulerPickResponse{
		AuthID:            "keep-auth",
		Handled:           true,
		ExcludeCandidates: []string{"keep-excluded"},
	}
	if errUnmarshal := json.Unmarshal([]byte(`{"reject":true}`), &resp2); errUnmarshal != nil {
		t.Fatalf("json.Unmarshal() error = %v", errUnmarshal)
	}
	if resp2.AuthID != "keep-auth" {
		t.Fatalf("AuthID = %q, want keep-auth", resp2.AuthID)
	}
	if !resp2.Handled {
		t.Fatalf("Handled = %v, want true", resp2.Handled)
	}
	if !resp2.Reject {
		t.Fatalf("Reject = %v, want true", resp2.Reject)
	}
	if !slices.Equal(resp2.ExcludeCandidates, []string{"keep-excluded"}) {
		t.Fatalf("ExcludeCandidates = %v, want [keep-excluded]", resp2.ExcludeCandidates)
	}

	// Verify that non-array or non-string exclude_candidates payloads fail cleanly.
	for _, badPayload := range []string{`{"exclude_candidates":"not-array"}`, `{"exclude_candidates":["ok",123]}`} {
		var badResp SchedulerPickResponse
		if errBad := json.Unmarshal([]byte(badPayload), &badResp); errBad == nil {
			t.Fatalf("json.Unmarshal(%s) error = nil, want error", badPayload)
		}
	}
}

func TestSchedulerPickResponseRejectDetailsJSON(t *testing.T) {
	const wantBody = `{"error":{"code":"usage_limit_reached","type":"usage_limit_reached","message":"Plan quota exhausted","resets_at":1893456000,"resets_in_seconds":3600}}`

	for _, tc := range []struct {
		name    string
		payload string
	}{
		{
			name: "snake_case",
			payload: `{
				"handled": true,
				"reject": true,
				"reject_code": "usage_limit_reached",
				"reject_reason": "Plan quota exhausted",
				"reject_http_status": 429,
				"reject_retry_after_seconds": 3600,
				"reject_body": { "error": { "code": "usage_limit_reached", "type": "usage_limit_reached", "message": "Plan quota exhausted", "resets_at": 1893456000, "resets_in_seconds": 3600 } }
			}`,
		},
		{
			name: "pascal_case",
			payload: `{
				"Handled": true,
				"Reject": true,
				"RejectCode": "usage_limit_reached",
				"RejectReason": "Plan quota exhausted",
				"RejectHTTPStatus": 429,
				"RejectRetryAfterSeconds": 3600,
				"RejectBody": { "error": { "code": "usage_limit_reached", "type": "usage_limit_reached", "message": "Plan quota exhausted", "resets_at": 1893456000, "resets_in_seconds": 3600 } }
			}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var resp SchedulerPickResponse
			if errUnmarshal := json.Unmarshal([]byte(tc.payload), &resp); errUnmarshal != nil {
				t.Fatalf("json.Unmarshal() error = %v", errUnmarshal)
			}
			if !resp.Handled || !resp.Reject {
				t.Fatalf("Handled/Reject = (%v, %v), want (true, true)", resp.Handled, resp.Reject)
			}
			if resp.RejectHTTPStatus != http.StatusTooManyRequests {
				t.Fatalf("RejectHTTPStatus = %d, want 429", resp.RejectHTTPStatus)
			}
			if resp.RejectRetryAfterSeconds != 3600 {
				t.Fatalf("RejectRetryAfterSeconds = %d, want 3600", resp.RejectRetryAfterSeconds)
			}
			if string(resp.RejectBody) != wantBody {
				t.Fatalf("RejectBody = %s, want %s", string(resp.RejectBody), wantBody)
			}

			// Round-trip via json.Marshal -> json.Unmarshal preserves all fields.
			raw, errMarshal := json.Marshal(resp)
			if errMarshal != nil {
				t.Fatalf("json.Marshal() error = %v", errMarshal)
			}
			var roundTripped SchedulerPickResponse
			if errRoundTrip := json.Unmarshal(raw, &roundTripped); errRoundTrip != nil {
				t.Fatalf("round-trip json.Unmarshal() error = %v", errRoundTrip)
			}
			if roundTripped.RejectHTTPStatus != 429 || roundTripped.RejectRetryAfterSeconds != 3600 || string(roundTripped.RejectBody) != wantBody {
				t.Fatalf("round-tripped = %#v", roundTripped)
			}
		})
	}

	// Round-trip when RejectBody is nil (marshals as null) must succeed.
	nilBodyRaw, errMarshal := json.Marshal(SchedulerPickResponse{Handled: true, AuthID: "auth-1"})
	if errMarshal != nil {
		t.Fatalf("json.Marshal(nil RejectBody) error = %v", errMarshal)
	}
	var nilBodyResp SchedulerPickResponse
	if errUnmarshal := json.Unmarshal(nilBodyRaw, &nilBodyResp); errUnmarshal != nil {
		t.Fatalf("json.Unmarshal(nil RejectBody) error = %v", errUnmarshal)
	}
	if nilBodyResp.RejectBody != nil {
		t.Fatalf("RejectBody = %s, want nil", string(nilBodyResp.RejectBody))
	}

	// Overwriting with explicit zero/null clears existing values; omitting preserves them.
	existing := SchedulerPickResponse{
		RejectHTTPStatus:        http.StatusTooManyRequests,
		RejectRetryAfterSeconds: 60,
		RejectBody:              json.RawMessage(`{"error":{"type":"old"}}`),
	}
	if errUnmarshal := json.Unmarshal([]byte(`{"reject":true}`), &existing); errUnmarshal != nil {
		t.Fatalf("json.Unmarshal(omitted) error = %v", errUnmarshal)
	}
	if existing.RejectHTTPStatus != 429 || existing.RejectRetryAfterSeconds != 60 || len(existing.RejectBody) == 0 {
		t.Fatalf("omitted fields were not preserved: %#v", existing)
	}
	if errUnmarshal := json.Unmarshal([]byte(`{"reject_http_status":0,"reject_retry_after_seconds":0,"reject_body":null}`), &existing); errUnmarshal != nil {
		t.Fatalf("json.Unmarshal(clear) error = %v", errUnmarshal)
	}
	if existing.RejectHTTPStatus != 0 || existing.RejectRetryAfterSeconds != 0 || existing.RejectBody != nil {
		t.Fatalf("cleared fields = %#v, want zero/nil", existing)
	}

	// Non-object reject_body payloads are dropped without invalidating the scheduling decision.
	for _, payload := range []string{
		`{"handled":true,"reject":true,"reject_http_status":429,"reject_body":"plain-string"}`,
		`{"handled":true,"reject":true,"reject_http_status":429,"reject_body":[1,2,3]}`,
		`{"handled":true,"reject":true,"reject_http_status":429,"reject_body":123}`,
		`{"handled":true,"reject":true,"reject_http_status":429,"reject_body":true}`,
	} {
		resp := SchedulerPickResponse{RejectBody: json.RawMessage(`{"error":{"type":"stale"}}`)}
		if errUnmarshal := json.Unmarshal([]byte(payload), &resp); errUnmarshal != nil {
			t.Fatalf("json.Unmarshal(%s) error = %v, want nil", payload, errUnmarshal)
		}
		if !resp.Handled || !resp.Reject || resp.RejectHTTPStatus != http.StatusTooManyRequests || resp.RejectBody != nil {
			t.Fatalf("json.Unmarshal(%s) = %#v, want Handled=true Reject=true Status=429 Body=nil", payload, resp)
		}
	}

	// Irrelevant non-object reject_body on a normal auth selection must not break picking.
	var selectedResp SchedulerPickResponse
	if errUnmarshal := json.Unmarshal([]byte(`{"handled":true,"auth_id":"auth-1","reject_body":[]}`), &selectedResp); errUnmarshal != nil {
		t.Fatalf("json.Unmarshal(auth pick with invalid reject_body) error = %v", errUnmarshal)
	}
	if !selectedResp.Handled || selectedResp.Reject || selectedResp.AuthID != "auth-1" || selectedResp.RejectBody != nil {
		t.Fatalf("selectedResp = %#v, want Handled=true AuthID=auth-1 RejectBody=nil", selectedResp)
	}
}

func TestModelRouteTypesExposeRoutingFields(t *testing.T) {
	request := ModelRouteRequest{
		Plugin:         Metadata{Name: "router-plugin"},
		PluginID:       "router-plugin-id",
		SourceFormat:   "anthropic",
		RequestedModel: "claude-sonnet",
		Stream:         true,
		Headers:        http.Header{"X-Test": []string{"1"}},
		Query:          url.Values{"beta": []string{"true"}},
		Body:           []byte(`{"model":"claude-sonnet"}`),
		Metadata:       map[string]any{"tenant": "demo"},
	}
	response := ModelRouteResponse{
		Handled:    true,
		TargetKind: ModelRouteTargetExecutor,
		Target:     "claude-websearch-plugin",
		Reason:     "typed websearch",
	}

	if request.Plugin.Name != "router-plugin" {
		t.Fatalf("Plugin.Name = %q", request.Plugin.Name)
	}
	if request.PluginID != "router-plugin-id" {
		t.Fatalf("PluginID = %q", request.PluginID)
	}
	if request.SourceFormat != "anthropic" || request.RequestedModel != "claude-sonnet" || !request.Stream {
		t.Fatalf("request main fields = %#v", request)
	}
	if request.Headers.Get("X-Test") != "1" {
		t.Fatalf("Headers = %#v", request.Headers)
	}
	if request.Query.Get("beta") != "true" {
		t.Fatalf("Query = %#v", request.Query)
	}
	if string(request.Body) != `{"model":"claude-sonnet"}` {
		t.Fatalf("Body = %q", request.Body)
	}
	if request.Metadata["tenant"] != "demo" {
		t.Fatalf("Metadata = %#v", request.Metadata)
	}
	if !response.Handled || response.Target != "claude-websearch-plugin" || response.Reason != "typed websearch" {
		t.Fatalf("ModelRouteResponse = %#v", response)
	}
}

func (compileTimePlugin) RegisterModels(context.Context, ModelRegistrationRequest) (ModelRegistrationResponse, error) {
	return ModelRegistrationResponse{}, nil
}

func (compileTimePlugin) StaticModels(context.Context, StaticModelRequest) (ModelResponse, error) {
	return ModelResponse{}, nil
}

func (compileTimePlugin) ModelsForAuth(context.Context, AuthModelRequest) (ModelResponse, error) {
	return ModelResponse{}, nil
}

func (compileTimePlugin) Identifier() string { return "compile-time" }

func (compileTimePlugin) ParseAuth(context.Context, AuthParseRequest) (AuthParseResponse, error) {
	return AuthParseResponse{}, nil
}

func (compileTimePlugin) StartLogin(context.Context, AuthLoginStartRequest) (AuthLoginStartResponse, error) {
	return AuthLoginStartResponse{}, nil
}

func (compileTimePlugin) PollLogin(context.Context, AuthLoginPollRequest) (AuthLoginPollResponse, error) {
	return AuthLoginPollResponse{}, nil
}

func (compileTimePlugin) RefreshAuth(context.Context, AuthRefreshRequest) (AuthRefreshResponse, error) {
	return AuthRefreshResponse{}, nil
}

func (compileTimePlugin) Authenticate(context.Context, FrontendAuthRequest) (FrontendAuthResponse, error) {
	return FrontendAuthResponse{}, nil
}

func (compileTimePlugin) Pick(context.Context, SchedulerPickRequest) (SchedulerPickResponse, error) {
	return SchedulerPickResponse{}, nil
}

func (compileTimePlugin) RouteModel(context.Context, ModelRouteRequest) (ModelRouteResponse, error) {
	return ModelRouteResponse{}, nil
}

func (compileTimePlugin) Execute(context.Context, ExecutorRequest) (ExecutorResponse, error) {
	return ExecutorResponse{}, nil
}

func (compileTimePlugin) ExecuteStream(context.Context, ExecutorRequest) (ExecutorStreamResponse, error) {
	return ExecutorStreamResponse{}, nil
}

func (compileTimePlugin) CountTokens(context.Context, ExecutorRequest) (ExecutorResponse, error) {
	return ExecutorResponse{}, nil
}

func (compileTimePlugin) HttpRequest(context.Context, ExecutorHTTPRequest) (ExecutorHTTPResponse, error) {
	return ExecutorHTTPResponse{}, nil
}

func (compileTimePlugin) Do(context.Context, HTTPRequest) (HTTPResponse, error) {
	return HTTPResponse{}, nil
}

func (compileTimePlugin) DoStream(context.Context, HTTPRequest) (HTTPStreamResponse, error) {
	return HTTPStreamResponse{}, nil
}

func (compileTimePlugin) TranslateRequest(context.Context, RequestTransformRequest) (PayloadResponse, error) {
	return PayloadResponse{}, nil
}

func (compileTimePlugin) NormalizeRequest(context.Context, RequestTransformRequest) (PayloadResponse, error) {
	return PayloadResponse{}, nil
}

func (compileTimePlugin) TranslateResponse(context.Context, ResponseTransformRequest) (PayloadResponse, error) {
	return PayloadResponse{}, nil
}

func (compileTimePlugin) NormalizeResponse(context.Context, ResponseTransformRequest) (PayloadResponse, error) {
	return PayloadResponse{}, nil
}

func (compileTimePlugin) InterceptRequestBeforeAuth(context.Context, RequestInterceptRequest) (RequestInterceptResponse, error) {
	return RequestInterceptResponse{}, nil
}

func (compileTimePlugin) InterceptRequestAfterAuth(context.Context, RequestInterceptRequest) (RequestInterceptResponse, error) {
	return RequestInterceptResponse{}, nil
}

func (compileTimePlugin) HandleRequestComplete(context.Context, RequestCompletion) error { return nil }

func (compileTimePlugin) InterceptResponse(context.Context, ResponseInterceptRequest) (ResponseInterceptResponse, error) {
	return ResponseInterceptResponse{}, nil
}

func (compileTimePlugin) InterceptStreamChunk(context.Context, StreamChunkInterceptRequest) (StreamChunkInterceptResponse, error) {
	return StreamChunkInterceptResponse{}, nil
}

func (compileTimePlugin) ObserveWebSocketResponseEvent(context.Context, WebSocketResponseEvent) error {
	return nil
}

func (compileTimePlugin) ApplyThinking(context.Context, ThinkingApplyRequest) (PayloadResponse, error) {
	return PayloadResponse{}, nil
}

func (compileTimePlugin) HandleUsage(context.Context, UsageRecord) {}

func (compileTimePlugin) RegisterCommandLine(context.Context, CommandLineRegistrationRequest) (CommandLineRegistrationResponse, error) {
	return CommandLineRegistrationResponse{}, nil
}

func (compileTimePlugin) ExecuteCommandLine(context.Context, CommandLineExecutionRequest) (CommandLineExecutionResponse, error) {
	return CommandLineExecutionResponse{}, nil
}

func (compileTimePlugin) RegisterManagement(context.Context, ManagementRegistrationRequest) (ManagementRegistrationResponse, error) {
	return ManagementRegistrationResponse{}, nil
}

func (compileTimePlugin) HandleManagement(context.Context, ManagementRequest) (ManagementResponse, error) {
	return ManagementResponse{}, nil
}

func (compileTimePlugin) DescribeQuota(context.Context, QuotaDescribeRequest) (QuotaDescribeResponse, error) {
	return QuotaDescribeResponse{}, nil
}

func (compileTimePlugin) FetchQuota(context.Context, QuotaFetchRequest) (QuotaFetchResponse, error) {
	return QuotaFetchResponse{}, nil
}

func (compileTimePlugin) ResetQuota(context.Context, QuotaResetRequest) (QuotaResetResponse, error) {
	return QuotaResetResponse{}, nil
}

func (compileTimePlugin) Compact(context.Context, CompactionRequest) (CompactionResponse, error) {
	return CompactionResponse{}, nil
}

func (compileTimePlugin) SealCompaction(context.Context, CompactionSealRequest) (CompactionSealResponse, error) {
	return CompactionSealResponse{}, nil
}

func (compileTimePlugin) ExpandCompaction(context.Context, CompactionExpandRequest) (CompactionExpandResponse, error) {
	return CompactionExpandResponse{}, nil
}

func TestCompactionAndModelRouteAltTypesJSONRoundTrip(t *testing.T) {
	routeReq := ModelRouteRequest{
		SourceFormat:   "openai-response",
		RequestedModel: "claude-sonnet-5",
		Alt:            "responses/compact",
	}
	rawRoute, errRoute := json.Marshal(routeReq)
	if errRoute != nil {
		t.Fatalf("Marshal(ModelRouteRequest) error = %v", errRoute)
	}
	var decodedRoute ModelRouteRequest
	if errUnmarshal := json.Unmarshal(rawRoute, &decodedRoute); errUnmarshal != nil {
		t.Fatalf("Unmarshal(ModelRouteRequest) error = %v", errUnmarshal)
	}
	if decodedRoute.Alt != "responses/compact" {
		t.Fatalf("decodedRoute.Alt = %q, want responses/compact", decodedRoute.Alt)
	}

	compactResp := CompactionResponse{
		Handled:          true,
		SummaryPrompt:    "Custom summary prompt",
		SummaryBody:      []byte(`{"model":"claude-sonnet-5","input":[]}`),
		Summary:          "Concise state summary",
		EncryptedContent: "plugin-v1:capsule",
		ItemID:           "cmp_plugin_1",
		ResponseID:       "resp_plugin_1",
		Usage: &CompactionUsage{
			InputTokens:     100,
			OutputTokens:    40,
			TotalTokens:     140,
			CachedTokens:    20,
			ReasoningTokens: 5,
		},
		Headers: http.Header{"X-Compaction": []string{"plugin"}},
	}
	rawCompact, errCompact := json.Marshal(compactResp)
	if errCompact != nil {
		t.Fatalf("Marshal(CompactionResponse) error = %v", errCompact)
	}
	var decodedCompact CompactionResponse
	if errUnmarshal := json.Unmarshal(rawCompact, &decodedCompact); errUnmarshal != nil {
		t.Fatalf("Unmarshal(CompactionResponse) error = %v", errUnmarshal)
	}
	if !decodedCompact.Handled || decodedCompact.EncryptedContent != "plugin-v1:capsule" || decodedCompact.ItemID != "cmp_plugin_1" || decodedCompact.Usage == nil || decodedCompact.Usage.TotalTokens != 140 {
		t.Fatalf("decodedCompact = %#v", decodedCompact)
	}
}

func TestHostAffinityLookupTypes(t *testing.T) {
	if HostAffinityStatusBound != "bound" {
		t.Fatalf("HostAffinityStatusBound = %q", HostAffinityStatusBound)
	}
	if HostAffinityStatusUnbound != "unbound" {
		t.Fatalf("HostAffinityStatusUnbound = %q", HostAffinityStatusUnbound)
	}
	if HostAffinityStatusAmbiguous != "ambiguous" {
		t.Fatalf("HostAffinityStatusAmbiguous = %q", HostAffinityStatusAmbiguous)
	}
	if HostAffinityStatusUnsupported != "unsupported" {
		t.Fatalf("HostAffinityStatusUnsupported = %q", HostAffinityStatusUnsupported)
	}

	req := HostAffinityLookupRequest{
		Provider:  "anthropic",
		Model:     "claude-3-7-sonnet",
		SessionID: "sess-1",
	}
	data, errMarshal := json.Marshal(req)
	if errMarshal != nil {
		t.Fatalf("marshal request: %v", errMarshal)
	}
	var decodedReq HostAffinityLookupRequest
	if errUnmarshal := json.Unmarshal(data, &decodedReq); errUnmarshal != nil {
		t.Fatalf("unmarshal request: %v", errUnmarshal)
	}
	if decodedReq != req {
		t.Fatalf("decoded request = %#v, want %#v", decodedReq, req)
	}

	resp := HostAffinityLookupResponse{
		Status:      HostAffinityStatusBound,
		AuthIndex:   "idx-1",
		Disabled:    true,
		Unavailable: false,
	}
	respData, errRespMarshal := json.Marshal(resp)
	if errRespMarshal != nil {
		t.Fatalf("marshal response: %v", errRespMarshal)
	}
	var decodedResp HostAffinityLookupResponse
	if errRespUnmarshal := json.Unmarshal(respData, &decodedResp); errRespUnmarshal != nil {
		t.Fatalf("unmarshal response: %v", errRespUnmarshal)
	}
	if decodedResp.Status != resp.Status || decodedResp.AuthIndex != resp.AuthIndex || decodedResp.Disabled != resp.Disabled {
		t.Fatalf("decoded response = %#v, want %#v", decodedResp, resp)
	}
}

func TestBaseURLInUsageRecordAndHostAuthFileEntry(t *testing.T) {
	record := UsageRecord{
		Provider: "codex",
		Model:    "gpt-5.6-luna",
		BaseURL:  "https://custom-gateway.example.com/v1",
	}
	if record.BaseURL != "https://custom-gateway.example.com/v1" {
		t.Fatalf("UsageRecord.BaseURL = %q, want %q", record.BaseURL, "https://custom-gateway.example.com/v1")
	}

	entry := HostAuthFileEntry{
		ID:      "test-auth",
		BaseURL: "https://custom-auth.example.com/v1",
	}
	data, errMarshal := json.Marshal(entry)
	if errMarshal != nil {
		t.Fatalf("marshal HostAuthFileEntry: %v", errMarshal)
	}
	if !strings.Contains(string(data), `"base_url":"https://custom-auth.example.com/v1"`) {
		t.Fatalf("marshaled json does not contain base_url key: %s", string(data))
	}
	var decoded HostAuthFileEntry
	if errUnmarshal := json.Unmarshal(data, &decoded); errUnmarshal != nil {
		t.Fatalf("unmarshal HostAuthFileEntry: %v", errUnmarshal)
	}
	if decoded.BaseURL != "https://custom-auth.example.com/v1" {
		t.Fatalf("decoded HostAuthFileEntry.BaseURL = %q, want %q", decoded.BaseURL, "https://custom-auth.example.com/v1")
	}

	entryEmpty := HostAuthFileEntry{ID: "test-empty"}
	emptyData, errEmptyMarshal := json.Marshal(entryEmpty)
	if errEmptyMarshal != nil {
		t.Fatalf("marshal empty HostAuthFileEntry: %v", errEmptyMarshal)
	}
	if strings.Contains(string(emptyData), "base_url") {
		t.Fatalf("empty base_url should be omitted, got: %s", string(emptyData))
	}
}

func TestUsageRecordResponseModelServiceTierAndStream(t *testing.T) {
	record := UsageRecord{
		Provider:            "codex",
		Model:               "gpt-5.6-luna",
		ResponseModel:       "gpt-5.6-luna-2026-05-13",
		ResponseServiceTier: "scale",
		Stream:              true,
	}
	if record.ResponseModel != "gpt-5.6-luna-2026-05-13" {
		t.Fatalf("UsageRecord.ResponseModel = %q, want %q", record.ResponseModel, "gpt-5.6-luna-2026-05-13")
	}
	if record.ResponseServiceTier != "scale" {
		t.Fatalf("UsageRecord.ResponseServiceTier = %q, want %q", record.ResponseServiceTier, "scale")
	}
	if !record.Stream {
		t.Fatalf("UsageRecord.Stream = %v, want true", record.Stream)
	}
}

func TestUsageRecordRequestIDAndTraceID(t *testing.T) {
	record := UsageRecord{
		RequestID:   "b5db448b-3d6d-495c-9c71-f925b68926cb",
		TraceID:     "00000001",
		SelectionID: "7e57d004-2b97-4e7a-b45f-5387367791cd",
		Provider:    "codex",
		Model:       "gpt-5.6-luna",
	}
	if record.RequestID != "b5db448b-3d6d-495c-9c71-f925b68926cb" {
		t.Fatalf("UsageRecord.RequestID = %q, want %q", record.RequestID, "b5db448b-3d6d-495c-9c71-f925b68926cb")
	}
	if record.TraceID != "00000001" {
		t.Fatalf("UsageRecord.TraceID = %q, want %q", record.TraceID, "00000001")
	}
	if record.SelectionID != "7e57d004-2b97-4e7a-b45f-5387367791cd" {
		t.Fatalf("UsageRecord.SelectionID = %q, want %q", record.SelectionID, "7e57d004-2b97-4e7a-b45f-5387367791cd")
	}
	if SelectionIDMetadataKey != "selection_id" {
		t.Fatalf("SelectionIDMetadataKey = %q, want selection_id", SelectionIDMetadataKey)
	}
}

func TestUsageDetailModalityTokenCounters(t *testing.T) {
	int64Ptr := func(v int64) *int64 { return &v }
	record := UsageRecord{
		Provider: "openai",
		Model:    "gpt-image-2.5-flare",
		Detail: UsageDetail{
			InputTokens:       80,
			OutputTokens:      1056,
			CachedTokens:      40,
			CacheReadTokens:   40,
			TotalTokens:       1136,
			TextInputTokens:   int64Ptr(30),
			ImageInputTokens:  int64Ptr(50),
			AudioInputTokens:  int64Ptr(0),
			VideoInputTokens:  nil,
			FileInputTokens:   int64Ptr(12),
			CachedTextTokens:  int64Ptr(25),
			CachedImageTokens: int64Ptr(15),
			CachedAudioTokens: int64Ptr(0),
			TextOutputTokens:  int64Ptr(0),
			ImageOutputTokens: int64Ptr(1056),
			AudioOutputTokens: nil,
		},
	}

	raw, errMarshal := json.Marshal(record)
	if errMarshal != nil {
		t.Fatalf("Marshal(UsageRecord) error = %v", errMarshal)
	}
	var decoded UsageRecord
	if errUnmarshal := json.Unmarshal(raw, &decoded); errUnmarshal != nil {
		t.Fatalf("Unmarshal(UsageRecord) error = %v", errUnmarshal)
	}
	got := decoded.Detail
	if got.InputTokens != 80 || got.OutputTokens != 1056 || got.TotalTokens != 1136 {
		t.Fatalf("aggregate Detail = %+v", got)
	}
	if got.TextInputTokens == nil || *got.TextInputTokens != 30 {
		t.Fatalf("TextInputTokens = %v, want 30", got.TextInputTokens)
	}
	if got.ImageInputTokens == nil || *got.ImageInputTokens != 50 {
		t.Fatalf("ImageInputTokens = %v, want 50", got.ImageInputTokens)
	}
	if got.AudioInputTokens == nil || *got.AudioInputTokens != 0 {
		t.Fatalf("AudioInputTokens = %v, want explicit 0", got.AudioInputTokens)
	}
	if got.VideoInputTokens != nil {
		t.Fatalf("VideoInputTokens = %v, want nil", got.VideoInputTokens)
	}
	if got.FileInputTokens == nil || *got.FileInputTokens != 12 {
		t.Fatalf("FileInputTokens = %v, want 12", got.FileInputTokens)
	}
	if got.CachedTextTokens == nil || *got.CachedTextTokens != 25 {
		t.Fatalf("CachedTextTokens = %v, want 25", got.CachedTextTokens)
	}
	if got.CachedImageTokens == nil || *got.CachedImageTokens != 15 {
		t.Fatalf("CachedImageTokens = %v, want 15", got.CachedImageTokens)
	}
	if got.CachedAudioTokens == nil || *got.CachedAudioTokens != 0 {
		t.Fatalf("CachedAudioTokens = %v, want explicit 0", got.CachedAudioTokens)
	}
	if got.TextOutputTokens == nil || *got.TextOutputTokens != 0 {
		t.Fatalf("TextOutputTokens = %v, want explicit 0", got.TextOutputTokens)
	}
	if got.ImageOutputTokens == nil || *got.ImageOutputTokens != 1056 {
		t.Fatalf("ImageOutputTokens = %v, want 1056", got.ImageOutputTokens)
	}
	if got.AudioOutputTokens != nil {
		t.Fatalf("AudioOutputTokens = %v, want nil", got.AudioOutputTokens)
	}
}

func TestUsageDetailCacheCreationTTLCounters(t *testing.T) {
	int64Ptr := func(v int64) *int64 { return &v }
	record := UsageRecord{
		Provider: "claude",
		Model:    "claude-sonnet-4-6",
		Detail: UsageDetail{
			InputTokens:           100,
			OutputTokens:          50,
			CacheCreationTokens:   1500,
			TotalTokens:           1650,
			CacheCreation5mTokens: int64Ptr(1000),
			CacheCreation1hTokens: int64Ptr(500),
		},
	}

	raw, errMarshal := json.Marshal(record)
	if errMarshal != nil {
		t.Fatalf("Marshal(UsageRecord) error = %v", errMarshal)
	}
	var decoded UsageRecord
	if errUnmarshal := json.Unmarshal(raw, &decoded); errUnmarshal != nil {
		t.Fatalf("Unmarshal(UsageRecord) error = %v", errUnmarshal)
	}
	got := decoded.Detail
	if got.CacheCreationTokens != 1500 {
		t.Fatalf("CacheCreationTokens = %d, want 1500", got.CacheCreationTokens)
	}
	if got.CacheCreation5mTokens == nil || *got.CacheCreation5mTokens != 1000 {
		t.Fatalf("CacheCreation5mTokens = %v, want 1000", got.CacheCreation5mTokens)
	}
	if got.CacheCreation1hTokens == nil || *got.CacheCreation1hTokens != 500 {
		t.Fatalf("CacheCreation1hTokens = %v, want 500", got.CacheCreation1hTokens)
	}

	zeroAndNil := UsageRecord{
		Provider: "claude",
		Model:    "claude-sonnet-4-6",
		Detail: UsageDetail{
			CacheCreationTokens:   0,
			CacheCreation5mTokens: int64Ptr(0),
			CacheCreation1hTokens: nil,
		},
	}
	rawZero, errMarshalZero := json.Marshal(zeroAndNil)
	if errMarshalZero != nil {
		t.Fatalf("Marshal(zeroAndNil) error = %v", errMarshalZero)
	}
	var decodedZero UsageRecord
	if errUnmarshalZero := json.Unmarshal(rawZero, &decodedZero); errUnmarshalZero != nil {
		t.Fatalf("Unmarshal(zeroAndNil) error = %v", errUnmarshalZero)
	}
	if decodedZero.Detail.CacheCreation5mTokens == nil || *decodedZero.Detail.CacheCreation5mTokens != 0 {
		t.Fatalf("CacheCreation5mTokens = %v, want explicit 0", decodedZero.Detail.CacheCreation5mTokens)
	}
	if decodedZero.Detail.CacheCreation1hTokens != nil {
		t.Fatalf("CacheCreation1hTokens = %v, want nil", decodedZero.Detail.CacheCreation1hTokens)
	}
}

func TestQuotaPayloadJSON(t *testing.T) {
	// Test camelCase input
	camelJSON := []byte(`{
		"subscription": {"plan":"Pro","tierName":"Tier 1","tierId":"t-1"},
		"summary": [
			{"key":"credits_used","label":"Credits used","value":1740.28,"unit":"credits","format":"number"},
			{"key":"charged","label":"Charged","value":29.61,"format":"currency","currency":"USD"}
		],
		"serverTimeOffsetMs": 100,
		"groups": [
			{
				"displayName": "Daily Quota",
				"buckets": [
					{"window":"daily","remainingFraction":0.8,"resetTime":"2026-09-13T00:00:00Z","description":"80% left"}
				]
			}
		]
	}`)

	var respCamel QuotaFetchResponse
	if err := json.Unmarshal(camelJSON, &respCamel); err != nil {
		t.Fatalf("unmarshal camelCase JSON failed: %v", err)
	}
	if respCamel.Subscription == nil || respCamel.Subscription.TierName != "Tier 1" || respCamel.Subscription.TierID != "t-1" {
		t.Fatalf("unexpected camel subscription: %+v", respCamel.Subscription)
	}
	if len(respCamel.Summary) != 2 || respCamel.Summary[0].Key != "credits_used" || respCamel.Summary[0].Value != 1740.28 || respCamel.Summary[1].Currency != "USD" {
		t.Fatalf("unexpected camel summary: %+v", respCamel.Summary)
	}
	if respCamel.ServerTimeOffsetMs != 100 {
		t.Fatalf("unexpected server time offset: %d", respCamel.ServerTimeOffsetMs)
	}
	if len(respCamel.Groups) != 1 || respCamel.Groups[0].DisplayName != "Daily Quota" {
		t.Fatalf("unexpected camel groups: %+v", respCamel.Groups)
	}
	if len(respCamel.Groups[0].Buckets) != 1 || respCamel.Groups[0].Buckets[0].RemainingFraction != 0.8 || respCamel.Groups[0].Buckets[0].ResetTime != "2026-09-13T00:00:00Z" {
		t.Fatalf("unexpected camel bucket: %+v", respCamel.Groups[0].Buckets)
	}

	// Test snake_case input
	snakeJSON := []byte(`{
		"subscription": {"plan":"Free","tier_name":"Tier Free","tier_id":"t-free"},
		"server_time_offset_ms": 200,
		"groups": [
			{
				"display_name": "Monthly Quota",
				"buckets": [
					{"window":"monthly","remaining_fraction":0.5,"reset_time":"2026-10-01T00:00:00Z","description":"50% left"}
				]
			}
		]
	}`)

	var respSnake QuotaFetchResponse
	if err := json.Unmarshal(snakeJSON, &respSnake); err != nil {
		t.Fatalf("unmarshal snake_case JSON failed: %v", err)
	}
	if respSnake.Subscription == nil || respSnake.Subscription.TierName != "Tier Free" || respSnake.Subscription.TierID != "t-free" {
		t.Fatalf("unexpected snake subscription: %+v", respSnake.Subscription)
	}
	if respSnake.ServerTimeOffsetMs != 200 {
		t.Fatalf("unexpected server time offset: %d", respSnake.ServerTimeOffsetMs)
	}
	if len(respSnake.Groups) != 1 || respSnake.Groups[0].DisplayName != "Monthly Quota" {
		t.Fatalf("unexpected snake groups: %+v", respSnake.Groups)
	}
	if len(respSnake.Groups[0].Buckets) != 1 || respSnake.Groups[0].Buckets[0].RemainingFraction != 0.5 || respSnake.Groups[0].Buckets[0].ResetTime != "2026-10-01T00:00:00Z" {
		t.Fatalf("unexpected snake bucket: %+v", respSnake.Groups[0].Buckets)
	}
}

func TestQuotaBucketZeroRemainingFractionPreserved(t *testing.T) {
	// remainingFraction is 0 (exhausted), while remaining_fraction has a fallback value
	rawJSON := []byte(`{"remainingFraction":0,"remaining_fraction":0.8}`)
	var bucket QuotaBucket
	if err := json.Unmarshal(rawJSON, &bucket); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}
	if bucket.RemainingFraction != 0 {
		t.Fatalf("expected remainingFraction 0 to be preserved, got %f", bucket.RemainingFraction)
	}
}

func TestHostModelCatalogTypes(t *testing.T) {
	emptyReqData, errMarshalEmpty := json.Marshal(HostModelCatalogRequest{})
	if errMarshalEmpty != nil {
		t.Fatalf("marshal empty request: %v", errMarshalEmpty)
	}
	if string(emptyReqData) != "{}" {
		t.Fatalf("marshaled empty request = %s, want {}", string(emptyReqData))
	}

	req := HostModelCatalogRequest{Model: "claude-sonnet-5-5", Provider: "claude"}
	reqData, errMarshalReq := json.Marshal(req)
	if errMarshalReq != nil {
		t.Fatalf("marshal request: %v", errMarshalReq)
	}
	for _, field := range []string{`"model":`, `"provider":`} {
		if !strings.Contains(string(reqData), field) {
			t.Fatalf("HostModelCatalogRequest JSON missing %s: %s", field, string(reqData))
		}
	}
	var decodedReq HostModelCatalogRequest
	if errUnmarshalReq := json.Unmarshal(reqData, &decodedReq); errUnmarshalReq != nil {
		t.Fatalf("unmarshal request: %v", errUnmarshalReq)
	}
	if decodedReq != req {
		t.Fatalf("decoded request = %#v, want %#v", decodedReq, req)
	}

	resp := HostModelCatalogResponse{
		Models: []HostModelCatalogEntry{
			{
				ID:                         "claude-sonnet-5-5",
				Object:                     "model",
				Created:                    1735689600,
				OwnedBy:                    "anthropic",
				Type:                       "claude",
				DisplayName:                "Claude Sonnet 5.5",
				Name:                       "models/claude-sonnet-5-5",
				Version:                    "2026-01",
				Description:                "Balanced Claude model",
				InputTokenLimit:            200000,
				OutputTokenLimit:           64000,
				SupportedGenerationMethods: []string{"messages"},
				ContextLength:              200000,
				MaxContextLength:           250000,
				MaxCompletionTokens:        64000,
				SupportedParameters:        []string{"temperature"},
				SupportedInputModalities:   []string{"TEXT", "IMAGE"},
				SupportedOutputModalities:  []string{"TEXT"},
				SupportsWebSearch:          true,
				SupportsDecisions:          true,
				Thinking: &HostModelCatalogThinking{
					Min:            1024,
					Max:            32768,
					ZeroAllowed:    true,
					DynamicAllowed: true,
					DisableType:    "between_tools",
					Levels:         []string{"low", "high"},
					Modes:          []string{"ultra", "persistent"},
				},
				UserDefined: true,
				Providers:   []string{"claude"},
			},
		},
	}
	respData, errMarshalResp := json.Marshal(resp)
	if errMarshalResp != nil {
		t.Fatalf("marshal response: %v", errMarshalResp)
	}
	for _, field := range []string{
		`"models":`,
		`"id":`,
		`"object":`,
		`"owned_by":`,
		`"display_name":`,
		`"context_length":`,
		`"max_context_length":`,
		`"max_completion_tokens":`,
		`"supports_web_search":`,
		`"supports_decisions":`,
		`"user_defined":`,
		`"providers":`,
		`"zero_allowed":`,
		`"dynamic_allowed":`,
		`"disable_type":`,
		`"modes":`,
	} {
		if !strings.Contains(string(respData), field) {
			t.Fatalf("HostModelCatalogResponse JSON missing %s: %s", field, string(respData))
		}
	}
	var decodedResp HostModelCatalogResponse
	if errUnmarshalResp := json.Unmarshal(respData, &decodedResp); errUnmarshalResp != nil {
		t.Fatalf("unmarshal response: %v", errUnmarshalResp)
	}
	if len(decodedResp.Models) != 1 ||
		decodedResp.Models[0].ID != "claude-sonnet-5-5" ||
		decodedResp.Models[0].DisplayName != "Claude Sonnet 5.5" ||
		decodedResp.Models[0].Thinking == nil ||
		decodedResp.Models[0].Thinking.DisableType != "between_tools" ||
		len(decodedResp.Models[0].Thinking.Modes) != 2 ||
		decodedResp.Models[0].Thinking.Modes[0] != "ultra" ||
		decodedResp.Models[0].Thinking.Modes[1] != "persistent" ||
		len(decodedResp.Models[0].Providers) != 1 ||
		decodedResp.Models[0].Providers[0] != "claude" {
		t.Fatalf("decoded response = %#v, want %#v", decodedResp, resp)
	}

	emptyRespData, errMarshalEmptyResp := json.Marshal(HostModelCatalogResponse{Models: []HostModelCatalogEntry{}})
	if errMarshalEmptyResp != nil {
		t.Fatalf("marshal empty response: %v", errMarshalEmptyResp)
	}
	if string(emptyRespData) != `{"models":[]}` {
		t.Fatalf(`empty response JSON = %s, want {"models":[]}`, string(emptyRespData))
	}
}

func TestHostAuthModelsTypes(t *testing.T) {
	emptyReqData, errMarshalEmpty := json.Marshal(HostAuthModelsRequest{})
	if errMarshalEmpty != nil {
		t.Fatalf("marshal empty request: %v", errMarshalEmpty)
	}
	if string(emptyReqData) != "{}" {
		t.Fatalf("marshaled empty request = %s, want {}", string(emptyReqData))
	}

	req := HostAuthModelsRequest{AuthIndex: "idx-codex-1"}
	reqData, errMarshalReq := json.Marshal(req)
	if errMarshalReq != nil {
		t.Fatalf("marshal request: %v", errMarshalReq)
	}
	var decodedReq HostAuthModelsRequest
	if errUnmarshalReq := json.Unmarshal(reqData, &decodedReq); errUnmarshalReq != nil {
		t.Fatalf("unmarshal request: %v", errUnmarshalReq)
	}
	if decodedReq != req {
		t.Fatalf("decoded request = %#v, want %#v", decodedReq, req)
	}

	resp := HostAuthModelsResponse{
		Credentials: []HostAuthModels{
			{
				ID:        "codex-auth-1",
				AuthIndex: "idx-codex-1",
				Provider:  "codex",
				Models:    []string{"codex/gpt-5.6-sol", "codex/gpt-6-astra"},
			},
		},
	}
	respData, errMarshalResp := json.Marshal(resp)
	if errMarshalResp != nil {
		t.Fatalf("marshal response: %v", errMarshalResp)
	}
	var decodedResp HostAuthModelsResponse
	if errUnmarshalResp := json.Unmarshal(respData, &decodedResp); errUnmarshalResp != nil {
		t.Fatalf("unmarshal response: %v", errUnmarshalResp)
	}
	if len(decodedResp.Credentials) != 1 ||
		decodedResp.Credentials[0].ID != "codex-auth-1" ||
		decodedResp.Credentials[0].AuthIndex != "idx-codex-1" ||
		decodedResp.Credentials[0].Provider != "codex" ||
		len(decodedResp.Credentials[0].Models) != 2 {
		t.Fatalf("decoded response = %#v, want %#v", decodedResp, resp)
	}
}

func TestUsageAttributionAndExecutorResponsesJSON(t *testing.T) {
	attr := UsageAttribution{
		AuthIndex: "idx-1",
		AuthType:  "oauth",
		Source:    "acct@example.com",
	}
	raw, errMarshal := json.Marshal(attr)
	if errMarshal != nil {
		t.Fatalf("marshal UsageAttribution error = %v", errMarshal)
	}
	var decodedMap map[string]string
	if errUnmarshalMap := json.Unmarshal(raw, &decodedMap); errUnmarshalMap != nil {
		t.Fatalf("unmarshal UsageAttribution map error = %v", errUnmarshalMap)
	}
	for key, want := range map[string]string{
		"auth_index": attr.AuthIndex,
		"auth_type":  attr.AuthType,
		"source":     attr.Source,
	} {
		if decodedMap[key] != want {
			t.Fatalf("decodedMap[%q] = %q, want %q (raw=%s)", key, decodedMap[key], want, raw)
		}
	}

	var decoded UsageAttribution
	if errUnmarshal := json.Unmarshal(raw, &decoded); errUnmarshal != nil {
		t.Fatalf("unmarshal UsageAttribution error = %v", errUnmarshal)
	}
	if decoded != attr {
		t.Fatalf("decoded = %+v, want %+v", decoded, attr)
	}

	resp := ExecutorResponse{
		Payload:     []byte(`{"ok":true}`),
		Headers:     http.Header{"Content-Type": []string{"application/json"}},
		Attribution: &attr,
	}
	respBytes, errRespMarshal := json.Marshal(resp)
	if errRespMarshal != nil {
		t.Fatalf("marshal ExecutorResponse error = %v", errRespMarshal)
	}
	var decodedResp ExecutorResponse
	if errRespUnmarshal := json.Unmarshal(respBytes, &decodedResp); errRespUnmarshal != nil {
		t.Fatalf("unmarshal ExecutorResponse error = %v", errRespUnmarshal)
	}
	if decodedResp.Attribution == nil || *decodedResp.Attribution != attr {
		t.Fatalf("decodedResp.Attribution = %+v, want %+v", decodedResp.Attribution, attr)
	}

	streamJSON := []byte(`{"attribution":{"auth_index":"idx-stream","auth_type":"oauth","source":"stream-u"}}`)
	var decodedStream ExecutorStreamResponse
	if errStreamUnmarshal := json.Unmarshal(streamJSON, &decodedStream); errStreamUnmarshal != nil {
		t.Fatalf("unmarshal ExecutorStreamResponse error = %v", errStreamUnmarshal)
	}
	if decodedStream.Attribution == nil ||
		decodedStream.Attribution.AuthIndex != "idx-stream" ||
		decodedStream.Attribution.AuthType != "oauth" ||
		decodedStream.Attribution.Source != "stream-u" {
		t.Fatalf("decodedStream = %+v", decodedStream)
	}
}

func TestResponseInterceptRequestKindFieldOrderAndJSON(t *testing.T) {
	if ResponseInterceptKindModelList != "model_list" {
		t.Fatalf("ResponseInterceptKindModelList = %q, want %q", ResponseInterceptKindModelList, "model_list")
	}
	if ResponseInterceptKindExecution != "execution" {
		t.Fatalf("ResponseInterceptKindExecution = %q, want %q", ResponseInterceptKindExecution, "execution")
	}
	if ResponseInterceptKindCountTokens != "count_tokens" {
		t.Fatalf("ResponseInterceptKindCountTokens = %q, want %q", ResponseInterceptKindCountTokens, "count_tokens")
	}

	reqType := reflect.TypeFor[ResponseInterceptRequest]()
	if reqType.NumField() == 0 {
		t.Fatal("ResponseInterceptRequest has no fields")
	}
	firstField := reqType.Field(0)
	if firstField.Name != "Kind" {
		t.Fatalf("ResponseInterceptRequest.Field(0).Name = %q, want %q", firstField.Name, "Kind")
	}
	if firstField.Type.Kind() != reflect.String {
		t.Fatalf("ResponseInterceptRequest.Field(0).Type = %v, want string", firstField.Type)
	}
	if firstField.Tag != "" {
		t.Fatalf("ResponseInterceptRequest.Field(0).Tag = %q, want empty tag", firstField.Tag)
	}

	raw, errMarshal := json.Marshal(ResponseInterceptRequest{
		Kind:      ResponseInterceptKindModelList,
		RequestID: "req-1",
		Body:      []byte(`{"object":"list"}`),
	})
	if errMarshal != nil {
		t.Fatalf("marshal ResponseInterceptRequest: %v", errMarshal)
	}
	if !strings.HasPrefix(string(raw), `{"Kind":"model_list",`) {
		t.Fatalf("marshaled ResponseInterceptRequest = %s, want leading Kind field", raw)
	}
	var decoded ResponseInterceptRequest
	if errUnmarshal := json.Unmarshal(raw, &decoded); errUnmarshal != nil {
		t.Fatalf("unmarshal ResponseInterceptRequest: %v", errUnmarshal)
	}
	if decoded.Kind != ResponseInterceptKindModelList || decoded.RequestID != "req-1" {
		t.Fatalf("decoded = %+v, want Kind=%q RequestID=%q", decoded, ResponseInterceptKindModelList, "req-1")
	}
}

func TestUsageMeasurementJSONRoundTripAndExplicitZero(t *testing.T) {
	credit := 0.01
	zero := 0.0
	resp := ExecutorResponse{
		Payload: []byte(`{"id":"resp-1"}`),
		UsageMeasurements: []UsageMeasurement{
			{Name: "workbuddy.credits", Value: &credit, Unit: "credits"},
			{Name: "workbuddy.zero_check", Value: &zero},
		},
	}

	raw, errMarshal := json.Marshal(resp)
	if errMarshal != nil {
		t.Fatalf("marshal ExecutorResponse: %v", errMarshal)
	}
	if !strings.Contains(string(raw), `"usage_measurements":[{"name":"workbuddy.credits","value":0.01,"unit":"credits"},{"name":"workbuddy.zero_check","value":0}]`) {
		t.Fatalf("marshaled ExecutorResponse = %s, want fractional and explicit zero measurements", raw)
	}

	var decoded ExecutorResponse
	if errUnmarshal := json.Unmarshal(raw, &decoded); errUnmarshal != nil {
		t.Fatalf("unmarshal ExecutorResponse: %v", errUnmarshal)
	}
	if len(decoded.UsageMeasurements) != 2 {
		t.Fatalf("decoded.UsageMeasurements len = %d, want 2", len(decoded.UsageMeasurements))
	}
	if decoded.UsageMeasurements[0].Value == nil || *decoded.UsageMeasurements[0].Value != 0.01 || decoded.UsageMeasurements[0].Unit != "credits" {
		t.Fatalf("measurement[0] = %+v, want value=0.01 unit=credits", decoded.UsageMeasurements[0])
	}
	if decoded.UsageMeasurements[1].Value == nil || *decoded.UsageMeasurements[1].Value != 0 {
		t.Fatalf("measurement[1] = %+v, want explicit non-nil zero", decoded.UsageMeasurements[1])
	}

	// Compile-time and runtime comparability checks for public UsageDetail.
	comparableUsageDetailMap := map[UsageDetail]struct{}{
		{InputTokens: 12}: {},
	}
	if _, ok := comparableUsageDetailMap[UsageDetail{InputTokens: 12}]; !ok {
		t.Fatal("UsageDetail map lookup failed")
	}
	if (UsageDetail{InputTokens: 12}) != (UsageDetail{InputTokens: 12}) {
		t.Fatal("UsageDetail equality comparison failed")
	}

	emptyDetailRaw, errMarshalEmpty := json.Marshal(UsageDetail{InputTokens: 12})
	if errMarshalEmpty != nil {
		t.Fatalf("marshal empty UsageDetail: %v", errMarshalEmpty)
	}
	if strings.Contains(string(emptyDetailRaw), "measurements") {
		t.Fatalf("empty UsageDetail JSON = %s, want measurements omitted", emptyDetailRaw)
	}

	detailWithMeasurements := UsageDetail{
		InputTokens: 12,
		Measurements: UsageMeasurementsPtr([]UsageMeasurement{
			{Name: "workbuddy.credits", Value: &credit, Unit: "credits"},
			{Name: "workbuddy.zero_check", Value: &zero},
		}),
	}
	detailRaw, errMarshalDetail := json.Marshal(detailWithMeasurements)
	if errMarshalDetail != nil {
		t.Fatalf("marshal UsageDetail with measurements: %v", errMarshalDetail)
	}
	if !strings.Contains(string(detailRaw), `"measurements":[{"name":"workbuddy.credits","value":0.01,"unit":"credits"},{"name":"workbuddy.zero_check","value":0}]`) {
		t.Fatalf("marshaled UsageDetail = %s, want measurements JSON array", detailRaw)
	}
	var decodedDetail UsageDetail
	if errUnmarshalDetail := json.Unmarshal(detailRaw, &decodedDetail); errUnmarshalDetail != nil {
		t.Fatalf("unmarshal UsageDetail: %v", errUnmarshalDetail)
	}
	decodedSlice := decodedDetail.MeasurementSlice()
	if len(decodedSlice) != 2 || decodedSlice[0].Value == nil || *decodedSlice[0].Value != 0.01 || decodedSlice[1].Value == nil || *decodedSlice[1].Value != 0 {
		t.Fatalf("decoded UsageDetail measurements = %+v", decodedSlice)
	}

	chunkRaw, errMarshalChunk := json.Marshal(ExecutorStreamChunk{
		UsageMeasurements: []UsageMeasurement{{Name: "workbuddy.credits", Value: &credit, Unit: "credits"}},
	})
	if errMarshalChunk != nil {
		t.Fatalf("marshal ExecutorStreamChunk: %v", errMarshalChunk)
	}
	var decodedChunk ExecutorStreamChunk
	if errUnmarshalChunk := json.Unmarshal(chunkRaw, &decodedChunk); errUnmarshalChunk != nil {
		t.Fatalf("unmarshal ExecutorStreamChunk: %v", errUnmarshalChunk)
	}
	if len(decodedChunk.UsageMeasurements) != 1 || decodedChunk.UsageMeasurements[0].Value == nil || *decodedChunk.UsageMeasurements[0].Value != 0.01 {
		t.Fatalf("decodedChunk.UsageMeasurements = %+v, want workbuddy.credits=0.01", decodedChunk.UsageMeasurements)
	}
}

func TestSessionBindingRestoreTypesJSONRoundTrip(t *testing.T) {
	startedAt := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	now := startedAt.Add(5 * time.Minute)
	lastActive := startedAt.Add(-3 * time.Minute)
	expiresAt := lastActive.Add(time.Hour)

	lookupReq := SessionBindingRestoreLookupRequest{
		BindingKey:       "sbr1:abc123",
		SessionKey:       "sbs1:def456",
		AliasSessionKeys: []string{"sbs1:alias1"},
		Provider:         "claude",
		Model:            "claude-sonnet-4-5",
		AffinityTTL:      time.Hour,
		HostStartedAt:    startedAt,
		Now:              now,
		Candidates: []SchedulerAuthCandidate{
			{ID: "auth-a", Provider: "claude", Priority: 1},
			{ID: "auth-b", Provider: "claude", Priority: 2},
		},
	}
	rawReq, errMarshalReq := json.Marshal(lookupReq)
	if errMarshalReq != nil {
		t.Fatalf("Marshal(lookupReq) error = %v", errMarshalReq)
	}
	var gotReq SessionBindingRestoreLookupRequest
	if errUnmarshalReq := json.Unmarshal(rawReq, &gotReq); errUnmarshalReq != nil {
		t.Fatalf("Unmarshal(lookupReq) error = %v", errUnmarshalReq)
	}
	if gotReq.BindingKey != lookupReq.BindingKey || gotReq.SessionKey != lookupReq.SessionKey ||
		gotReq.Provider != lookupReq.Provider || gotReq.AffinityTTL != lookupReq.AffinityTTL ||
		!gotReq.HostStartedAt.Equal(startedAt) || !gotReq.Now.Equal(now) || len(gotReq.Candidates) != 2 {
		t.Fatalf("decoded lookupReq = %+v, want %+v", gotReq, lookupReq)
	}

	lookupResp := SessionBindingRestoreLookupResponse{
		Handled:      true,
		AuthID:       "auth-b",
		LastActiveAt: lastActive,
		ExpiresAt:    expiresAt,
		CrossAccount: true,
	}
	rawResp, errMarshalResp := json.Marshal(lookupResp)
	if errMarshalResp != nil {
		t.Fatalf("Marshal(lookupResp) error = %v", errMarshalResp)
	}
	var gotResp SessionBindingRestoreLookupResponse
	if errUnmarshalResp := json.Unmarshal(rawResp, &gotResp); errUnmarshalResp != nil {
		t.Fatalf("Unmarshal(lookupResp) error = %v", errUnmarshalResp)
	}
	if !gotResp.Handled || gotResp.AuthID != "auth-b" || !gotResp.LastActiveAt.Equal(lastActive) || !gotResp.ExpiresAt.Equal(expiresAt) || !gotResp.CrossAccount {
		t.Fatalf("decoded lookupResp = %+v, want %+v", gotResp, lookupResp)
	}

	evt := SessionBindingRestoreEvent{
		Kind:             SessionBindingRestoreEventRestored,
		BindingKey:       "sbr1:abc123",
		SessionKey:       "sbs1:def456",
		AliasSessionKeys: []string{"sbs1:alias1"},
		Provider:         "claude",
		Model:            "claude-sonnet-4-5",
		AuthID:           "auth-b",
		AffinityTTL:      time.Hour,
		ObservedAt:       now,
		ExpiresAt:        now.Add(time.Hour),
		HostStartedAt:    startedAt,
		CrossAccount:     true,
		Committed:        true,
		Sequence:         7,
	}
	rawEvt, errMarshalEvt := json.Marshal(evt)
	if errMarshalEvt != nil {
		t.Fatalf("Marshal(evt) error = %v", errMarshalEvt)
	}
	var gotEvt SessionBindingRestoreEvent
	if errUnmarshalEvt := json.Unmarshal(rawEvt, &gotEvt); errUnmarshalEvt != nil {
		t.Fatalf("Unmarshal(evt) error = %v", errUnmarshalEvt)
	}
	if gotEvt.Kind != SessionBindingRestoreEventRestored || gotEvt.Sequence != 7 || !gotEvt.Committed || !gotEvt.CrossAccount || gotEvt.Model != "claude-sonnet-4-5" || len(gotEvt.AliasSessionKeys) != 1 {
		t.Fatalf("decoded evt = %+v, want %+v", gotEvt, evt)
	}

	rel := SessionBindingRestoreReleaseEvent{
		SessionKeys:   []string{"sbs1:def456"},
		BindingKeys:   []string{"sbr1:abc123"},
		AuthID:        "auth-b",
		ExcludeModels: []string{"claude-opus-4-1"},
		ReleasedAt:    now,
		Sequence:      8,
	}
	rawRel, errMarshalRel := json.Marshal(rel)
	if errMarshalRel != nil {
		t.Fatalf("Marshal(rel) error = %v", errMarshalRel)
	}
	var gotRel SessionBindingRestoreReleaseEvent
	if errUnmarshalRel := json.Unmarshal(rawRel, &gotRel); errUnmarshalRel != nil {
		t.Fatalf("Unmarshal(rel) error = %v", errUnmarshalRel)
	}
	if len(gotRel.SessionKeys) != 1 || gotRel.SessionKeys[0] != "sbs1:def456" || len(gotRel.BindingKeys) != 1 || gotRel.BindingKeys[0] != "sbr1:abc123" || len(gotRel.ExcludeModels) != 1 || gotRel.ExcludeModels[0] != "claude-opus-4-1" || gotRel.AuthID != "auth-b" || gotRel.Sequence != 8 {
		t.Fatalf("decoded rel = %+v, want %+v", gotRel, rel)
	}
}

func TestDataPlaneRouteJSON(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"snake case", `{"Method":"POST","Path":"/v1/example","upstream_path":"/example"}`},
		{"go style", `{"Method":"POST","Path":"/v1/example","UpstreamPath":"/example"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var route DataPlaneRoute
			if err := json.Unmarshal([]byte(tc.raw), &route); err != nil {
				t.Fatalf("Unmarshal() error = %v", err)
			}
			if route.Method != "POST" || route.Path != "/v1/example" || route.UpstreamPath != "/example" {
				t.Fatalf("route = %#v, want POST /v1/example -> /example", route)
			}
		})
	}

	// Handler must never be serialised; a non-nil handler would otherwise make
	// the route impossible to marshal.
	raw, err := json.Marshal(DataPlaneRoute{
		Method:       "POST",
		Path:         "/v1/example",
		UpstreamPath: "/example",
		Handler:      dataPlaneHandlerStub{},
	})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if strings.Contains(string(raw), "Handler") {
		t.Fatalf("marshalled route contains the handler: %s", raw)
	}
	var roundTrip DataPlaneRoute
	if err := json.Unmarshal(raw, &roundTrip); err != nil {
		t.Fatalf("round-trip Unmarshal() error = %v", err)
	}
	if roundTrip.UpstreamPath != "/example" {
		t.Fatalf("round-trip upstream path = %q, want /example", roundTrip.UpstreamPath)
	}
}

type dataPlaneHandlerStub struct{}

func (dataPlaneHandlerStub) HandleDataPlane(context.Context, DataPlaneRequest) (DataPlaneResponse, error) {
	return DataPlaneResponse{}, nil
}
