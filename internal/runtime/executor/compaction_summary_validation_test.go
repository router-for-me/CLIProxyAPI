package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"google.golang.org/protobuf/encoding/protowire"
)

type compactionValidationUsageSink struct {
	authID         string
	sentinelAuthID string
	records        chan coreusage.Record
	barrier        chan struct{}
}

func (s *compactionValidationUsageSink) HandleUsage(_ context.Context, record coreusage.Record) {
	if s == nil {
		return
	}
	switch record.AuthID {
	case s.authID:
		s.records <- record
	case s.sentinelAuthID:
		select {
		case s.barrier <- struct{}{}:
		default:
		}
	}
}

type compactionValidationUsageNoop struct{}

func (compactionValidationUsageNoop) HandleUsage(context.Context, coreusage.Record) {}

func registerCompactionUsageCapture(t *testing.T, authID string) *compactionValidationUsageSink {
	t.Helper()
	sink := &compactionValidationUsageSink{
		authID:         authID,
		sentinelAuthID: authID + "::barrier",
		records:        make(chan coreusage.Record, 8),
		barrier:        make(chan struct{}, 1),
	}
	coreusage.RegisterNamedPlugin(t.Name(), sink)
	t.Cleanup(func() {
		coreusage.RegisterNamedPlugin(t.Name(), compactionValidationUsageNoop{})
	})
	return sink
}

func requireSingleUsageRecord(t *testing.T, sink *compactionValidationUsageSink) coreusage.Record {
	t.Helper()
	// Flush the FIFO usage dispatcher with a sentinel record so any duplicate
	// publish enqueued before this assertion is guaranteed to be observed.
	coreusage.PublishRecord(context.Background(), coreusage.Record{AuthID: sink.sentinelAuthID})
	select {
	case <-sink.barrier:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for usage dispatcher barrier")
	}
	var got []coreusage.Record
	for {
		select {
		case rec := <-sink.records:
			got = append(got, rec)
		default:
			if len(got) != 1 {
				t.Fatalf("expected single usage record, got %d: %+v", len(got), got)
			}
			return got[0]
		}
	}
}

func assertRequestScopedCompaction502(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var sErr statusErr
	if !errors.As(err, &sErr) {
		t.Fatalf("error = %T (%v), want statusErr", err, err)
	}
	if sErr.StatusCode() != http.StatusBadGateway {
		t.Fatalf("status code = %d, want %d (err=%v)", sErr.StatusCode(), http.StatusBadGateway, err)
	}
	if !sErr.IsRequestScoped() || !sErr.IsRequestStop() {
		t.Fatalf("statusErr flags = (requestScoped=%v, requestStop=%v), want (true, true)", sErr.IsRequestScoped(), sErr.IsRequestStop())
	}
}

func runCompactionMode(
	ctx context.Context,
	exec cliproxyauth.ProviderExecutor,
	auth *cliproxyauth.Auth,
	model string,
	stream bool,
	alt string,
) (cliproxyexecutor.Response, []byte, error) {
	var payload []byte
	if alt == "responses/compact" {
		payload = []byte(fmt.Sprintf("{\"model\":%q,\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"Remember marker ALPHA-9456.\"}]}]}", model))
	} else {
		payload = []byte(fmt.Sprintf("{\"model\":%q,\"stream\":%t,\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"Remember marker ALPHA-9456.\"}]},{\"type\":\"compaction_trigger\"}]}", model, stream))
	}
	req := cliproxyexecutor.Request{Model: model, Payload: payload}
	opts := cliproxyexecutor.Options{
		Alt:             alt,
		Stream:          stream,
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
	}
	if !stream {
		resp, errExec := exec.Execute(ctx, auth, req, opts)
		return resp, resp.Payload, errExec
	}
	res, errStream := exec.ExecuteStream(ctx, auth, req, opts)
	if errStream != nil {
		return cliproxyexecutor.Response{}, nil, errStream
	}
	var buf bytes.Buffer
	for chunk := range res.Chunks {
		if chunk.Err != nil {
			return cliproxyexecutor.Response{}, nil, chunk.Err
		}
		buf.Write(chunk.Payload)
	}
	return cliproxyexecutor.Response{}, buf.Bytes(), nil
}

func TestCompactionSummaryValidationAndUsage_Claude(t *testing.T) {
	claudeReply := func(content, stopReason string) string {
		stopJSON := "null"
		if stopReason != "" {
			stopJSON = fmt.Sprintf("%q", stopReason)
		}
		return fmt.Sprintf(
			"{\"id\":\"msg_9456\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-6\",\"content\":[%s],\"stop_reason\":%s,\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}",
			content,
			stopJSON,
		)
	}

	rejectedCases := []struct {
		name  string
		reply string
		alt   string
	}{
		{
			name:  "truncated_max_tokens",
			reply: claudeReply("{\"type\":\"text\",\"text\":\"Partial summary\"}", "max_tokens"),
		},
		{
			name:  "truncated_max_tokens_responses_compact",
			reply: claudeReply("{\"type\":\"text\",\"text\":\"Partial summary\"}", "max_tokens"),
			alt:   "responses/compact",
		},
		{
			name:  "truncated_context_window_exceeded",
			reply: claudeReply("{\"type\":\"text\",\"text\":\"Partial summary\"}", "model_context_window_exceeded"),
		},
		{
			name:  "tool_use_only",
			reply: claudeReply("{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"read_file\",\"input\":{}}", "tool_use"),
		},
		{
			name:  "text_and_tool_use_with_tool_use_stop",
			reply: claudeReply("{\"type\":\"text\",\"text\":\"Let me check.\"},{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"read_file\",\"input\":{}}", "tool_use"),
		},
		{
			name:  "text_and_tool_use_with_end_turn_stop",
			reply: claudeReply("{\"type\":\"text\",\"text\":\"Let me check.\"},{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"read_file\",\"input\":{}}", "end_turn"),
		},
		{
			name:  "pause_turn",
			reply: claudeReply("{\"type\":\"text\",\"text\":\"Paused summary\"}", "pause_turn"),
		},
		{
			name:  "missing_stop_reason",
			reply: claudeReply("{\"type\":\"text\",\"text\":\"Summary without stop reason\"}", ""),
		},
		{
			name:  "whitespace_only",
			reply: claudeReply("{\"type\":\"text\",\"text\":\" \\n\\t \"}", "end_turn"),
		},
		{
			name:  "thinking_only",
			reply: claudeReply("{\"type\":\"thinking\",\"thinking\":\"internal reasoning\"}", "end_turn"),
		},
	}

	for _, tc := range rejectedCases {
		modes := []bool{false, true}
		if tc.alt == "responses/compact" {
			modes = []bool{false}
		}
		for _, stream := range modes {
			t.Run(fmt.Sprintf("reject/%s/stream=%t", tc.name, stream), func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, tc.reply)
				}))
				defer server.Close()

				authID := fmt.Sprintf("claude-9456-reject-%s-%t", tc.name, stream)
				records := registerCompactionUsageCapture(t, authID)
				apiCap := logging.NewDeferredAPICapture()
				ctx := logging.WithDeferredAPICapture(context.Background(), apiCap)

				auth := &cliproxyauth.Auth{
					ID:       authID,
					Provider: "claude",
					Attributes: map[string]string{
						"api_key":  "test-key",
						"base_url": server.URL,
					},
				}
				exec := NewClaudeExecutor(&config.Config{})
				_, _, errRun := runCompactionMode(ctx, exec, auth, "claude-opus-5-6", stream, tc.alt)
				assertRequestScopedCompaction502(t, errRun)

				rec := requireSingleUsageRecord(t, records)
				if !rec.Failed {
					t.Fatalf("usage record Failed = false, want true (rec=%+v)", rec)
				}
				if rec.Detail.InputTokens != 10 || rec.Detail.OutputTokens != 5 {
					t.Fatalf("usage tokens = (%d, %d), want (10, 5)", rec.Detail.InputTokens, rec.Detail.OutputTokens)
				}
				if diags := apiCap.ResponseDiagnostics(); len(diags) == 0 {
					t.Fatal("expected deferred API diagnostic for rejected Claude compaction summary")
				}
			})
		}
	}

	acceptedCases := []struct {
		name  string
		reply string
		want  string
	}{
		{
			name:  "end_turn",
			reply: claudeReply("{\"type\":\"text\",\"text\":\"Complete summary.\"}", "end_turn"),
			want:  "Complete summary.",
		},
		{
			name:  "stop_sequence_with_thinking",
			reply: claudeReply("{\"type\":\"thinking\",\"thinking\":\"notes\"},{\"type\":\"text\",\"text\":\"Stop-sequence summary.\"}", "stop_sequence"),
			want:  "Stop-sequence summary.",
		},
	}

	for _, tc := range acceptedCases {
		t.Run("accept/"+tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.reply)
			}))
			defer server.Close()

			authID := "claude-9456-accept-" + tc.name
			records := registerCompactionUsageCapture(t, authID)
			auth := &cliproxyauth.Auth{
				ID:       authID,
				Provider: "claude",
				Attributes: map[string]string{
					"api_key":  "test-key",
					"base_url": server.URL,
				},
			}
			exec := NewClaudeExecutor(&config.Config{})
			resp, _, errRun := runCompactionMode(context.Background(), exec, auth, "claude-opus-5-6", false, "")
			if errRun != nil {
				t.Fatalf("Execute() error = %v", errRun)
			}
			capsule := ojson.GetBytesNoCopy(resp.Payload, "output.0.encrypted_content").String()
			plain, errUnseal := helps.UnsealAntigravityCompaction(capsule)
			if errUnseal != nil {
				t.Fatalf("UnsealAntigravityCompaction() error = %v", errUnseal)
			}
			if plain != tc.want {
				t.Fatalf("summary = %q, want %q", plain, tc.want)
			}
			rec := requireSingleUsageRecord(t, records)
			if rec.Failed {
				t.Fatalf("usage record Failed = true, want false (rec=%+v)", rec)
			}
			if rec.Detail.InputTokens != 10 || rec.Detail.OutputTokens != 5 {
				t.Fatalf("usage tokens = (%d, %d), want (10, 5)", rec.Detail.InputTokens, rec.Detail.OutputTokens)
			}
		})
	}
}

func TestCompactionSummaryValidationAndUsage_ClaudeStopsMultiAccountFallback(t *testing.T) {
	const model = "claude-opus-5-6-issue9456-fallback"
	var upstreamCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "{\"id\":\"msg_9456_trunc\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-6-issue9456-fallback\",\"content\":[{\"type\":\"text\",\"text\":\"Partial\"}],\"stop_reason\":\"max_tokens\",\"usage\":{\"input_tokens\":11,\"output_tokens\":6}}")
	}))
	defer server.Close()

	cfg := &config.Config{}
	manager := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
	manager.SetConfig(cfg)
	manager.SetRetryConfig(1, 0, 0)
	manager.RegisterExecutor(NewClaudeExecutor(cfg))

	for i := range 2 {
		account := &cliproxyauth.Auth{
			ID:       fmt.Sprintf("claude-9456-acct-%d", i),
			Provider: "claude",
			Status:   cliproxyauth.StatusActive,
			Attributes: map[string]string{
				"api_key":  fmt.Sprintf("key-%d", i),
				"base_url": server.URL,
			},
		}
		if _, errReg := manager.Register(cliproxyauth.WithSkipPersist(t.Context()), account); errReg != nil {
			t.Fatalf("register account: %v", errReg)
		}
		registry.GetGlobalRegistry().RegisterClient(account.ID, account.Provider, []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(account.ID) })
	}

	payload := []byte(fmt.Sprintf("{\"model\":%q,\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"Remember XYZ.\"}]},{\"type\":\"compaction_trigger\"}]}", model))
	_, errExec := manager.Execute(t.Context(), []string{"claude"}, cliproxyexecutor.Request{
		Model:   model,
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
	})
	if errExec == nil {
		t.Fatal("expected Execute() to fail on truncated Claude summary")
	}
	var statusCoder interface{ StatusCode() int }
	if !errors.As(errExec, &statusCoder) || statusCoder.StatusCode() != http.StatusBadGateway {
		t.Fatalf("error = %#v, want HTTP 502", errExec)
	}
	if calls := upstreamCalls.Load(); calls != 1 {
		t.Fatalf("upstreamCalls = %d, want 1 (request-stop must prevent multi-account fallback)", calls)
	}
}

func TestCompactionSummaryValidationAndUsage_OpenAICompat_Kimi_Meta(t *testing.T) {
	chatReply := func(message, finish string) string {
		return fmt.Sprintf(
			"{\"id\":\"chat_9456\",\"object\":\"chat.completion\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"message\":{\"role\":\"assistant\",%s},\"finish_reason\":%q}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}",
			message,
			finish,
		)
	}
	responsesReply := func(output, status string) string {
		return fmt.Sprintf(
			"{\"id\":\"resp_9456\",\"object\":\"response\",\"status\":%q,\"model\":\"m\",\"output\":[%s],\"usage\":{\"input_tokens\":10,\"output_tokens\":5,\"total_tokens\":15}}",
			status,
			output,
		)
	}
	sseReply := func(eventStatus, responseJSON string) string {
		return fmt.Sprintf("event: response.%s\ndata: {\"type\":\"response.%s\",\"response\":%s}\n\n", eventStatus, eventStatus, responseJSON)
	}

	const (
		fnCallItem  = "{\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"read_file\",\"arguments\":\"{}\"}"
		partialItem = "{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Partial\"}]}"
		blankItem   = "{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\" \\n\\t \"}]}"
		validItem   = "{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Complete summary.\"}]}"
	)

	type providerCase struct {
		name        string
		provider    string
		model       string
		pathSuffix  string
		contentType string
		client      cliproxyauth.ProviderExecutor
		rejected    map[string]string
		accepted    string
	}

	providers := []providerCase{
		{
			name:        "openai-compat",
			provider:    "openai-compatibility",
			model:       "deepseek",
			pathSuffix:  "/v1",
			contentType: "application/json",
			client:      NewOpenAICompatExecutor("openai-compatibility", &config.Config{}),
			rejected: map[string]string{
				"tool_call":      chatReply("\"content\":null,\"tool_calls\":[{\"id\":\"c1\",\"type\":\"function\",\"function\":{\"name\":\"read_file\",\"arguments\":\"{}\"}}]", "tool_calls"),
				"text_tool_call": chatReply("\"content\":\"Let me check\",\"tool_calls\":[{\"id\":\"c1\",\"type\":\"function\",\"function\":{\"name\":\"read_file\",\"arguments\":\"{}\"}}]", "tool_calls"),
				"truncated":      chatReply("\"content\":\"Partial\"", "length"),
				"blank":          chatReply("\"content\":\" \\n\\t \"", "stop"),
			},
			accepted: chatReply("\"content\":\"Complete summary.\"", "stop"),
		},
		{
			name:        "kimi",
			provider:    "kimi",
			model:       "kimi-k3",
			contentType: "application/json",
			client:      NewKimiExecutor(&config.Config{}),
			rejected: map[string]string{
				"tool_call":      responsesReply(fnCallItem, "completed"),
				"text_tool_call": responsesReply(partialItem+","+fnCallItem, "completed"),
				"truncated":      responsesReply(partialItem, "incomplete"),
				"blank":          responsesReply(blankItem, "completed"),
			},
			accepted: responsesReply(validItem, "completed"),
		},
		{
			name:        "meta",
			provider:    "meta",
			model:       "muse-wonder-1.0",
			contentType: "text/event-stream",
			client:      NewMetaExecutor(&config.Config{}),
			rejected: map[string]string{
				"tool_call":             sseReply("completed", responsesReply(fnCallItem, "completed")),
				"text_tool_call":        sseReply("completed", responsesReply(partialItem+","+fnCallItem, "completed")),
				"truncated":             sseReply("incomplete", responsesReply(partialItem, "incomplete")),
				"incomplete_event_only": sseReply("incomplete", responsesReply(validItem, "completed")),
				"blank":                 sseReply("completed", responsesReply(blankItem, "completed")),
			},
			accepted: sseReply("completed", responsesReply(validItem, "completed")),
		},
	}

	for _, p := range providers {
		for caseName, reply := range p.rejected {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/reject/%s/stream=%t", p.name, caseName, stream), func(t *testing.T) {
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						w.Header().Set("Content-Type", p.contentType)
						_, _ = io.WriteString(w, reply)
					}))
					defer server.Close()

					authID := fmt.Sprintf("compaction-9456-%s-%s-%t", p.name, caseName, stream)
					records := registerCompactionUsageCapture(t, authID)
					apiCap := logging.NewDeferredAPICapture()
					ctx := logging.WithDeferredAPICapture(context.Background(), apiCap)

					auth := &cliproxyauth.Auth{
						ID:       authID,
						Provider: p.provider,
						Attributes: map[string]string{
							"api_key":  "test-key",
							"base_url": server.URL + p.pathSuffix,
						},
					}
					_, _, errRun := runCompactionMode(ctx, p.client, auth, p.model, stream, "")
					assertRequestScopedCompaction502(t, errRun)

					rec := requireSingleUsageRecord(t, records)
					if !rec.Failed {
						t.Fatalf("usage record Failed = false, want true (rec=%+v)", rec)
					}
					if rec.Detail.InputTokens != 10 || rec.Detail.OutputTokens != 5 {
						t.Fatalf("usage tokens = (%d, %d), want (10, 5)", rec.Detail.InputTokens, rec.Detail.OutputTokens)
					}
					if diags := apiCap.ResponseDiagnostics(); len(diags) == 0 {
						t.Fatal("expected deferred API diagnostic for rejected compaction summary")
					}
				})
			}
		}

		t.Run(p.name+"/accept/valid", func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", p.contentType)
				_, _ = io.WriteString(w, p.accepted)
			}))
			defer server.Close()

			authID := fmt.Sprintf("compaction-9456-%s-accept", p.name)
			records := registerCompactionUsageCapture(t, authID)
			auth := &cliproxyauth.Auth{
				ID:       authID,
				Provider: p.provider,
				Attributes: map[string]string{
					"api_key":  "test-key",
					"base_url": server.URL + p.pathSuffix,
				},
			}
			resp, _, errRun := runCompactionMode(context.Background(), p.client, auth, p.model, false, "")
			if errRun != nil {
				t.Fatalf("Execute() error = %v", errRun)
			}
			capsule := ojson.GetBytesNoCopy(resp.Payload, "output.0.encrypted_content").String()
			plain, errUnseal := helps.UnsealAntigravityCompaction(capsule)
			if errUnseal != nil {
				t.Fatalf("UnsealAntigravityCompaction() error = %v", errUnseal)
			}
			if plain != "Complete summary." {
				t.Fatalf("summary = %q, want %q", plain, "Complete summary.")
			}
			rec := requireSingleUsageRecord(t, records)
			if rec.Failed {
				t.Fatalf("usage record Failed = true, want false (rec=%+v)", rec)
			}
			if rec.Detail.InputTokens != 10 || rec.Detail.OutputTokens != 5 {
				t.Fatalf("usage tokens = (%d, %d), want (10, 5)", rec.Detail.InputTokens, rec.Detail.OutputTokens)
			}
		})
	}
}

func devinCompactionTestFrames(text string, includeToolCall bool, stopReason uint64) []byte {
	var buf bytes.Buffer
	if text != "" {
		var textFrame []byte
		textFrame = protowire.AppendTag(textFrame, 3, protowire.BytesType)
		textFrame = protowire.AppendString(textFrame, text)
		buf.Write(helps.WrapConnectEnvelope(textFrame))
	}
	if includeToolCall {
		var tcInner []byte
		tcInner = protowire.AppendTag(tcInner, 1, protowire.BytesType)
		tcInner = protowire.AppendString(tcInner, "call_9456")
		tcInner = protowire.AppendTag(tcInner, 2, protowire.BytesType)
		tcInner = protowire.AppendString(tcInner, "read_file")
		tcInner = protowire.AppendTag(tcInner, 3, protowire.BytesType)
		tcInner = protowire.AppendString(tcInner, "{}")

		var tcFrame []byte
		tcFrame = protowire.AppendTag(tcFrame, 6, protowire.BytesType)
		tcFrame = protowire.AppendBytes(tcFrame, tcInner)
		buf.Write(helps.WrapConnectEnvelope(tcFrame))
	}
	if stopReason != 0 {
		var stopFrame []byte
		stopFrame = protowire.AppendTag(stopFrame, 5, protowire.VarintType)
		stopFrame = protowire.AppendVarint(stopFrame, stopReason)
		buf.Write(helps.WrapConnectEnvelope(stopFrame))
	}

	var usageInner []byte
	usageInner = protowire.AppendTag(usageInner, 2, protowire.VarintType)
	usageInner = protowire.AppendVarint(usageInner, 12)
	usageInner = protowire.AppendTag(usageInner, 3, protowire.VarintType)
	usageInner = protowire.AppendVarint(usageInner, 6)

	var usageFrame []byte
	usageFrame = protowire.AppendTag(usageFrame, 7, protowire.BytesType)
	usageFrame = protowire.AppendBytes(usageFrame, usageInner)
	buf.Write(helps.WrapConnectEnvelope(usageFrame))
	buf.Write(helps.WrapConnectEnvelopeWithFlag(helps.ConnectFlagEndStream, []byte("{}")))
	return buf.Bytes()
}

func TestCompactionSummaryValidationAndUsage_Devin(t *testing.T) {
	rejectedCases := []struct {
		name   string
		frames []byte
	}{
		{
			name:   "tool_call",
			frames: devinCompactionTestFrames("", true, 10),
		},
		{
			name:   "text_and_tool_call",
			frames: devinCompactionTestFrames("Let me check.", true, 10),
		},
		{
			name:   "truncated_max_tokens",
			frames: devinCompactionTestFrames("Partial summary.", false, 3),
		},
		{
			name:   "whitespace_only",
			frames: devinCompactionTestFrames(" \n\t ", false, 2),
		},
	}

	for _, tc := range rejectedCases {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("reject/%s/stream=%t", tc.name, stream), func(t *testing.T) {
				var seenBodies [][]byte
				var mu sync.Mutex
				mockRT := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					body, errRead := io.ReadAll(req.Body)
					if errRead != nil {
						return nil, errRead
					}
					mu.Lock()
					seenBodies = append(seenBodies, body)
					mu.Unlock()
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/connect+proto"}},
						Body:       io.NopCloser(bytes.NewReader(tc.frames)),
					}, nil
				})

				authID := fmt.Sprintf("devin-9456-reject-%s-%t", tc.name, stream)
				records := registerCompactionUsageCapture(t, authID)
				apiCap := logging.NewDeferredAPICapture()
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", mockRT)
				ctx = logging.WithDeferredAPICapture(ctx, apiCap)

				auth := &cliproxyauth.Auth{
					ID:         authID,
					Provider:   "devin",
					Attributes: map[string]string{"api_key": "test-devin-key"},
				}
				exec := NewDevinExecutor(&config.Config{})
				_, _, errRun := runCompactionMode(ctx, exec, auth, "devin/swe-2", stream, "")
				assertRequestScopedCompaction502(t, errRun)

				rec := requireSingleUsageRecord(t, records)
				if !rec.Failed {
					t.Fatalf("usage record Failed = false, want true (rec=%+v)", rec)
				}
				if rec.Detail.InputTokens != 12 || rec.Detail.OutputTokens != 6 {
					t.Fatalf("usage tokens = (%d, %d), want (12, 6)", rec.Detail.InputTokens, rec.Detail.OutputTokens)
				}
				if diags := apiCap.ResponseDiagnostics(); len(diags) == 0 {
					t.Fatal("expected deferred API diagnostic for rejected Devin compaction summary")
				}
				_ = seenBodies
			})
		}
	}

	t.Run("accept/valid", func(t *testing.T) {
		var seenBodies [][]byte
		ctx := devinCompactionContext(devinCompactionTestFrames("Complete Devin summary.", false, 2), &seenBodies)
		authID := "devin-9456-accept"
		records := registerCompactionUsageCapture(t, authID)
		auth := &cliproxyauth.Auth{
			ID:         authID,
			Provider:   "devin",
			Attributes: map[string]string{"api_key": "test-devin-key"},
		}
		exec := NewDevinExecutor(&config.Config{})
		resp, _, errRun := runCompactionMode(ctx, exec, auth, "devin/swe-2", false, "")
		if errRun != nil {
			t.Fatalf("Execute() error = %v", errRun)
		}
		capsule := ojson.GetBytesNoCopy(resp.Payload, "output.0.encrypted_content").String()
		plain, errUnseal := helps.UnsealAntigravityCompaction(capsule)
		if errUnseal != nil {
			t.Fatalf("UnsealAntigravityCompaction() error = %v", errUnseal)
		}
		if plain != "Complete Devin summary." {
			t.Fatalf("summary = %q, want %q", plain, "Complete Devin summary.")
		}
		rec := requireSingleUsageRecord(t, records)
		if rec.Failed {
			t.Fatalf("usage record Failed = true, want false (rec=%+v)", rec)
		}
		if rec.Detail.InputTokens != 12 || rec.Detail.OutputTokens != 6 {
			t.Fatalf("usage tokens = (%d, %d), want (12, 6)", rec.Detail.InputTokens, rec.Detail.OutputTokens)
		}
	})
}

func TestCompactionSummaryValidationAndUsage_CodexCompat(t *testing.T) {
	cases := []struct {
		name   string
		output string
	}{
		{
			name:   "whitespace_only",
			output: "[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\" \\n\\t \"}]}]",
		},
		{
			name:   "text_and_tool_call",
			output: "[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Let me check.\"}]},{\"type\":\"function_call\",\"call_id\":\"c1\",\"name\":\"read_file\",\"arguments\":\"{}\"}]",
		},
	}

	for _, tc := range cases {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				model := "codex-compat-9456-" + tc.name
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"completed\",\"model\":%q,\"output\":%s,\"usage\":{\"input_tokens\":14,\"output_tokens\":8,\"total_tokens\":22}}}\n\n", model, tc.output)
				}))
				defer server.Close()

				cfg := &config.Config{
					CodexKey: []config.CodexKey{{
						BaseURL: server.URL,
						Models:  []config.CodexModel{{Name: model, IsCompat: true}},
					}},
				}
				authID := fmt.Sprintf("codex-9456-%s-%t", tc.name, stream)
				records := registerCompactionUsageCapture(t, authID)
				auth := &cliproxyauth.Auth{
					ID:         authID,
					Provider:   "codex",
					Attributes: map[string]string{"base_url": server.URL},
				}
				exec := NewCodexExecutor(cfg)
				_, _, errRun := runCompactionMode(context.Background(), exec, auth, model, stream, "")
				assertRequestScopedCompaction502(t, errRun)

				rec := requireSingleUsageRecord(t, records)
				if !rec.Failed {
					t.Fatalf("usage record Failed = false, want true (rec=%+v)", rec)
				}
				if rec.Detail.InputTokens != 14 || rec.Detail.OutputTokens != 8 {
					t.Fatalf("usage tokens = (%d, %d), want (14, 8)", rec.Detail.InputTokens, rec.Detail.OutputTokens)
				}
			})
		}
	}
}

func TestCompactionSummaryValidationAndUsage_ClaudePluginSealHookBehavior(t *testing.T) {
	t.Run("rejected_summary_skips_seal_hook", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{\"id\":\"msg_9456_reject\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-6\",\"content\":[{\"type\":\"text\",\"text\":\"Partial.\"}],\"stop_reason\":\"max_tokens\",\"usage\":{\"input_tokens\":15,\"output_tokens\":7}}")
		}))
		defer server.Close()

		var sealCalled atomic.Bool
		authID := "claude-9456-seal-skipped"
		records := registerCompactionUsageCapture(t, authID)
		auth := &cliproxyauth.Auth{
			ID:       authID,
			Provider: "claude",
			Attributes: map[string]string{
				"api_key":  "test-key",
				"base_url": server.URL,
			},
		}
		payload := []byte("{\"model\":\"claude-opus-5-6\",\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"Remember XYZ.\"}]},{\"type\":\"compaction_trigger\"}]}")
		exec := NewClaudeExecutor(&config.Config{})
		_, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "claude-opus-5-6",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
			CompactionHooks: &cliproxyexecutor.CompactionHooks{
				Seal: func(_ context.Context, _ cliproxyexecutor.CompactionSealHookRequest) cliproxyexecutor.CompactionSealHookResponse {
					sealCalled.Store(true)
					return cliproxyexecutor.CompactionSealHookResponse{Handled: true, EncryptedContent: "plugin_capsule"}
				},
			},
		})
		assertRequestScopedCompaction502(t, errExec)
		if sealCalled.Load() {
			t.Fatal("Seal hook should not be invoked for rejected compaction summary")
		}
		rec := requireSingleUsageRecord(t, records)
		if !rec.Failed {
			t.Fatalf("usage record Failed = false, want true (rec=%+v)", rec)
		}
		if rec.Detail.InputTokens != 15 || rec.Detail.OutputTokens != 7 {
			t.Fatalf("usage tokens = (%d, %d), want (15, 7)", rec.Detail.InputTokens, rec.Detail.OutputTokens)
		}
	})

	t.Run("accepted_summary_strips_compaction_context_for_seal_hook", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{\"id\":\"msg_9456_seal\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-6\",\"content\":[{\"type\":\"text\",\"text\":\"Valid summary.\"}],\"stop_reason\":\"end_turn\",\"usage\":{\"input_tokens\":15,\"output_tokens\":7}}")
		}))
		defer server.Close()

		var sealHasCompactionState atomic.Bool
		authID := "claude-9456-seal-accepted"
		records := registerCompactionUsageCapture(t, authID)
		auth := &cliproxyauth.Auth{
			ID:       authID,
			Provider: "claude",
			Attributes: map[string]string{
				"api_key":  "test-key",
				"base_url": server.URL,
			},
		}
		payload := []byte("{\"model\":\"claude-opus-5-6\",\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"Remember XYZ.\"}]},{\"type\":\"compaction_trigger\"}]}")
		exec := NewClaudeExecutor(&config.Config{})
		resp, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "claude-opus-5-6",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
			CompactionHooks: &cliproxyexecutor.CompactionHooks{
				Seal: func(hookCtx context.Context, hookReq cliproxyexecutor.CompactionSealHookRequest) cliproxyexecutor.CompactionSealHookResponse {
					if claudeCompactionSummaryStateFromContext(hookCtx) != nil {
						sealHasCompactionState.Store(true)
					}
					return cliproxyexecutor.CompactionSealHookResponse{
						Handled:          true,
						EncryptedContent: "plugin_capsule_" + strings.TrimSpace(hookReq.Summary),
						ResponseID:       "resp_plugin_9456",
						ItemID:           "cmp_plugin_9456",
					}
				},
			},
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if sealHasCompactionState.Load() {
			t.Fatal("Seal hook context should not inherit claudeCompactionSummaryState")
		}
		if got := ojson.GetBytesNoCopy(resp.Payload, "output.0.encrypted_content").String(); got != "plugin_capsule_Valid summary." {
			t.Fatalf("encrypted_content = %q, want %q", got, "plugin_capsule_Valid summary.")
		}
		rec := requireSingleUsageRecord(t, records)
		if rec.Failed {
			t.Fatalf("usage record Failed = true, want false (rec=%+v)", rec)
		}
		if rec.Detail.InputTokens != 15 || rec.Detail.OutputTokens != 7 {
			t.Fatalf("usage tokens = (%d, %d), want (15, 7)", rec.Detail.InputTokens, rec.Detail.OutputTokens)
		}
	})
}

func TestCompactionSummaryValidationAndUsage_ClaudeEdgeCases(t *testing.T) {
	t.Run("non_string_text_and_cross_format_fallback_rejected", func(t *testing.T) {
		cases := []struct {
			name  string
			reply string
		}{
			{
				name:  "bool_text",
				reply: "{\"id\":\"msg_bool\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-6\",\"content\":[{\"type\":\"text\",\"text\":false}],\"stop_reason\":\"end_turn\",\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}",
			},
			{
				name:  "object_text",
				reply: "{\"id\":\"msg_obj\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-6\",\"content\":[{\"type\":\"text\",\"text\":{\"nested\":\"x\"}}],\"stop_reason\":\"end_turn\",\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}",
			},
			{
				name:  "cross_format_choices_ignored",
				reply: "{\"id\":\"msg_cross\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-6\",\"content\":[],\"choices\":[{\"message\":{\"role\":\"assistant\",\"content\":\"Sneaky chat summary\"}}],\"stop_reason\":\"end_turn\",\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, tc.reply)
				}))
				defer server.Close()

				authID := "claude-9456-edge-" + tc.name
				capture := registerCompactionUsageCapture(t, authID)
				apiCap := logging.NewDeferredAPICapture()
				ctx := logging.WithDeferredAPICapture(context.Background(), apiCap)
				auth := &cliproxyauth.Auth{
					ID:         authID,
					Provider:   "claude",
					Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL},
				}
				exec := NewClaudeExecutor(&config.Config{})
				_, _, errRun := runCompactionMode(ctx, exec, auth, "claude-opus-5-6", false, "")
				assertRequestScopedCompaction502(t, errRun)

				rec := requireSingleUsageRecord(t, capture)
				if !rec.Failed || rec.Detail.InputTokens != 10 || rec.Detail.OutputTokens != 5 {
					t.Fatalf("usage record = %+v, want Failed=true with (10, 5)", rec)
				}
				if len(apiCap.ResponseDiagnostics()) == 0 {
					t.Fatal("expected deferred API diagnostic")
				}
			})
		}
	})

	t.Run("policy_refusal_with_stop_details_returns_502_for_compaction_and_400_for_normal", func(t *testing.T) {
		const refusalJSON = "{\"id\":\"msg_refusal\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-6\",\"content\":[{\"type\":\"text\",\"text\":\"I cannot assist.\"}],\"stop_reason\":\"refusal\",\"stop_details\":{\"type\":\"refusal\",\"category\":\"cyber\",\"explanation\":\"policy blocked\"},\"usage\":{\"input_tokens\":13,\"output_tokens\":4}}"
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, refusalJSON)
		}))
		defer server.Close()

		// Compaction path must return request-scoped/request-stop HTTP 502 with failed usage.
		compactionAuthID := "claude-9456-refusal-compaction"
		compactionCapture := registerCompactionUsageCapture(t, compactionAuthID)
		compactionAPICap := logging.NewDeferredAPICapture()
		compactionCtx := logging.WithDeferredAPICapture(context.Background(), compactionAPICap)
		exec := NewClaudeExecutor(&config.Config{})
		_, _, errCompact := runCompactionMode(compactionCtx, exec, &cliproxyauth.Auth{
			ID:         compactionAuthID,
			Provider:   "claude",
			Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL},
		}, "claude-opus-5-6", false, "")
		assertRequestScopedCompaction502(t, errCompact)
		rec := requireSingleUsageRecord(t, compactionCapture)
		if !rec.Failed || rec.Detail.InputTokens != 13 || rec.Detail.OutputTokens != 4 {
			t.Fatalf("compaction refusal usage = %+v, want Failed=true with (13, 4)", rec)
		}
		if len(compactionAPICap.ResponseDiagnostics()) == 0 {
			t.Fatal("expected deferred API diagnostic for Claude compaction refusal")
		}

		// Normal non-compaction Claude request must keep returning HTTP 400.
		normalAuthID := "claude-9456-refusal-normal"
		normalCapture := registerCompactionUsageCapture(t, normalAuthID)
		normalPayload := []byte("{\"model\":\"claude-opus-5-6\",\"max_tokens\":64,\"messages\":[{\"role\":\"user\",\"content\":\"hello\"}]}")
		_, errNormal := exec.Execute(context.Background(), &cliproxyauth.Auth{
			ID:         normalAuthID,
			Provider:   "claude",
			Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL},
		}, cliproxyexecutor.Request{
			Model:   "claude-opus-5-6",
			Payload: normalPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatClaude,
			ResponseFormat:  sdktranslator.FormatClaude,
			OriginalRequest: normalPayload,
		})
		var sErr statusErr
		if !errors.As(errNormal, &sErr) || sErr.StatusCode() != http.StatusBadRequest {
			t.Fatalf("normal refusal error = %#v, want HTTP 400", errNormal)
		}
		normalRec := requireSingleUsageRecord(t, normalCapture)
		if !normalRec.Failed {
			t.Fatalf("normal refusal usage Failed = false, want true")
		}
	})

	t.Run("empty_200_response_returns_request_scoped_502_with_diagnostic_and_failed_usage", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		authID := "claude-9456-empty-200"
		capture := registerCompactionUsageCapture(t, authID)
		apiCap := logging.NewDeferredAPICapture()
		ctx := logging.WithDeferredAPICapture(context.Background(), apiCap)
		exec := NewClaudeExecutor(&config.Config{})
		_, _, errRun := runCompactionMode(ctx, exec, &cliproxyauth.Auth{
			ID:         authID,
			Provider:   "claude",
			Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL},
		}, "claude-opus-5-6", false, "")
		assertRequestScopedCompaction502(t, errRun)

		rec := requireSingleUsageRecord(t, capture)
		if !rec.Failed {
			t.Fatalf("usage record Failed = false, want true (rec=%+v)", rec)
		}
		if len(apiCap.ResponseDiagnostics()) == 0 {
			t.Fatal("expected deferred API diagnostic for empty Claude compaction response")
		}
	})
}

func TestCompactionSummaryValidationAndUsage_MetaSparseTerminalAndTierOnlyUsage(t *testing.T) {
	t.Run("sparse_terminal_omitting_earlier_function_call_is_rejected", func(t *testing.T) {
		sse := strings.Join([]string{
			"event: response.output_item.done",
			"data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"function_call\",\"status\":\"completed\",\"call_id\":\"c1\",\"name\":\"read_file\",\"arguments\":\"{}\"}}",
			"",
			"event: response.completed",
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_sparse\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"muse-wonder-1.0\",\"output\":[{\"type\":\"message\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Summary text.\"}]}],\"usage\":{\"input_tokens\":16,\"output_tokens\":9,\"total_tokens\":25}}}",
			"",
			"",
		}, "\n")
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sse)
		}))
		defer server.Close()

		authID := "meta-9456-sparse-terminal"
		capture := registerCompactionUsageCapture(t, authID)
		apiCap := logging.NewDeferredAPICapture()
		ctx := logging.WithDeferredAPICapture(context.Background(), apiCap)
		exec := NewMetaExecutor(&config.Config{})
		_, _, errRun := runCompactionMode(ctx, exec, &cliproxyauth.Auth{
			ID:         authID,
			Provider:   "meta",
			Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL},
		}, "muse-wonder-1.0", false, "")
		assertRequestScopedCompaction502(t, errRun)

		rec := requireSingleUsageRecord(t, capture)
		if !rec.Failed || rec.Detail.InputTokens != 16 || rec.Detail.OutputTokens != 9 {
			t.Fatalf("usage record = %+v, want Failed=true with (16, 9)", rec)
		}
		if len(apiCap.ResponseDiagnostics()) == 0 {
			t.Fatal("expected deferred API diagnostic")
		}
	})

	t.Run("terminal_service_tier_only_preserves_earlier_stream_tokens", func(t *testing.T) {
		sse := strings.Join([]string{
			"event: response.in_progress",
			"data: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_tier\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":\"muse-wonder-1.0\",\"usage\":{\"input_tokens\":21,\"output_tokens\":8,\"total_tokens\":29}}}",
			"",
			"event: response.incomplete",
			"data: {\"type\":\"response.incomplete\",\"response\":{\"id\":\"resp_tier\",\"object\":\"response\",\"status\":\"incomplete\",\"model\":\"muse-wonder-1.0\",\"service_tier\":\"priority\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Partial\"}]}]}}",
			"",
			"",
		}, "\n")
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sse)
		}))
		defer server.Close()

		authID := "meta-9456-tier-only-terminal"
		capture := registerCompactionUsageCapture(t, authID)
		exec := NewMetaExecutor(&config.Config{})
		_, _, errRun := runCompactionMode(context.Background(), exec, &cliproxyauth.Auth{
			ID:         authID,
			Provider:   "meta",
			Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL},
		}, "muse-wonder-1.0", false, "")
		assertRequestScopedCompaction502(t, errRun)

		rec := requireSingleUsageRecord(t, capture)
		if !rec.Failed {
			t.Fatalf("usage record Failed = false, want true (rec=%+v)", rec)
		}
		if rec.Detail.InputTokens != 21 || rec.Detail.OutputTokens != 8 || rec.Detail.ResponseServiceTier != "priority" {
			t.Fatalf("usage detail = %+v, want input=21 output=8 tier=priority", rec.Detail)
		}
	})
}

func TestCompactionSummaryValidationAndUsage_KimiCachedAndReasoningOnlyUsage(t *testing.T) {
	cases := []struct {
		name          string
		usageJSON     string
		wantCached    int64
		wantReasoning int64
	}{
		{
			name:          "cached_only",
			usageJSON:     "{\"input_tokens\":0,\"output_tokens\":0,\"total_tokens\":0,\"input_tokens_details\":{\"cached_tokens\":9}}",
			wantCached:    9,
			wantReasoning: 0,
		},
		{
			name:          "reasoning_only",
			usageJSON:     "{\"input_tokens\":0,\"output_tokens\":0,\"total_tokens\":0,\"output_tokens_details\":{\"reasoning_tokens\":7}}",
			wantCached:    0,
			wantReasoning: 7,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, "{\"id\":\"resp_kimi_9456\",\"object\":\"response\",\"status\":\"incomplete\",\"model\":\"kimi-k3\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Partial\"}]}],\"usage\":%s}", tc.usageJSON)
			}))
			defer server.Close()

			authID := "kimi-9456-detail-" + tc.name
			capture := registerCompactionUsageCapture(t, authID)
			exec := NewKimiExecutor(&config.Config{})
			_, _, errRun := runCompactionMode(context.Background(), exec, &cliproxyauth.Auth{
				ID:         authID,
				Provider:   "kimi",
				Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL},
			}, "kimi-k3", false, "")
			assertRequestScopedCompaction502(t, errRun)

			rec := requireSingleUsageRecord(t, capture)
			if !rec.Failed {
				t.Fatalf("usage record Failed = false, want true (rec=%+v)", rec)
			}
			if rec.Detail.CachedTokens != tc.wantCached || rec.Detail.ReasoningTokens != tc.wantReasoning {
				t.Fatalf("usage detail = %+v, want cached=%d reasoning=%d", rec.Detail, tc.wantCached, tc.wantReasoning)
			}
		})
	}
}

func TestCompactionSummaryValidationAndUsage_ApplyPatchTranslationFailureRecordsUsageAnd502(t *testing.T) {
	const pluginSummaryBody = "{\"model\":\"m\",\"tools\":[{\"type\":\"custom\",\"name\":\"apply_patch\",\"description\":\"patch\"}],\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"Summarize\"}]}]}"

	t.Run("openai-compat", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{\"id\":\"chat_ap\",\"object\":\"chat.completion\",\"created\":1,\"model\":\"deepseek\",\"choices\":[{\"index\":0,\"message\":{\"role\":\"assistant\",\"content\":null,\"tool_calls\":[{\"id\":\"call_ap\",\"type\":\"function\",\"function\":{\"name\":\"apply_patch\",\"arguments\":\"{not-json\"}}]},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":17,\"completion_tokens\":6,\"total_tokens\":23}}")
		}))
		defer server.Close()

		authID := "openai-compat-9456-apply-patch"
		capture := registerCompactionUsageCapture(t, authID)
		apiCap := logging.NewDeferredAPICapture()
		ctx := logging.WithDeferredAPICapture(context.Background(), apiCap)
		payload := []byte("{\"model\":\"deepseek\",\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"Work\"}]},{\"type\":\"compaction_trigger\"}]}")
		exec := NewOpenAICompatExecutor("openai-compatibility", &config.Config{})
		_, errExec := exec.Execute(ctx, &cliproxyauth.Auth{
			ID:         authID,
			Provider:   "openai-compatibility",
			Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL + "/v1"},
		}, cliproxyexecutor.Request{
			Model:   "deepseek",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
			CompactionHooks: &cliproxyexecutor.CompactionHooks{
				Compact: func(_ context.Context, _ cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
					return cliproxyexecutor.CompactionHookResponse{
						Handled:     true,
						SummaryBody: []byte(pluginSummaryBody),
					}
				},
			},
		})
		assertRequestScopedCompaction502(t, errExec)
		rec := requireSingleUsageRecord(t, capture)
		if !rec.Failed || rec.Detail.InputTokens != 17 || rec.Detail.OutputTokens != 6 {
			t.Fatalf("usage record = %+v, want Failed=true with (17, 6)", rec)
		}
		if len(apiCap.ResponseDiagnostics()) == 0 {
			t.Fatal("expected deferred API diagnostic for OpenAI-compat apply_patch translation failure")
		}
	})

	t.Run("kimi", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{\"id\":\"resp_ap\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"kimi-k3\",\"output\":[{\"type\":\"function_call\",\"status\":\"completed\",\"call_id\":\"call_ap\",\"name\":\"apply_patch\",\"arguments\":\"{not-json\"}],\"usage\":{\"input_tokens\":19,\"output_tokens\":8,\"total_tokens\":27}}")
		}))
		defer server.Close()

		authID := "kimi-9456-apply-patch"
		capture := registerCompactionUsageCapture(t, authID)
		apiCap := logging.NewDeferredAPICapture()
		ctx := logging.WithDeferredAPICapture(context.Background(), apiCap)
		payload := []byte("{\"model\":\"kimi-k3\",\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"Work\"}]},{\"type\":\"compaction_trigger\"}]}")
		exec := NewKimiExecutor(&config.Config{})
		_, errExec := exec.Execute(ctx, &cliproxyauth.Auth{
			ID:         authID,
			Provider:   "kimi",
			Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL},
		}, cliproxyexecutor.Request{
			Model:   "kimi-k3",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
			CompactionHooks: &cliproxyexecutor.CompactionHooks{
				Compact: func(_ context.Context, _ cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
					return cliproxyexecutor.CompactionHookResponse{
						Handled:     true,
						SummaryBody: []byte(pluginSummaryBody),
					}
				},
			},
		})
		assertRequestScopedCompaction502(t, errExec)
		rec := requireSingleUsageRecord(t, capture)
		if !rec.Failed || rec.Detail.InputTokens != 19 || rec.Detail.OutputTokens != 8 {
			t.Fatalf("usage record = %+v, want Failed=true with (19, 8)", rec)
		}
		if len(apiCap.ResponseDiagnostics()) == 0 {
			t.Fatal("expected deferred API diagnostic for Kimi apply_patch translation failure")
		}
	})
}

func TestCompactionSummaryValidationAndUsage_PluginSummaryBodyExpandsCapsules(t *testing.T) {
	capsule, errSeal := helps.SealAntigravityCompaction("PRIOR_CAPSULE_MARKER_9456", "kimi-k3")
	if errSeal != nil {
		t.Fatalf("SealAntigravityCompaction() error = %v", errSeal)
	}
	summaryBodyWithCapsule := []byte(fmt.Sprintf(
		"{\"model\":\"m\",\"input\":[{\"type\":\"compaction\",\"id\":\"cmp_prior\",\"encrypted_content\":%q},{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"Summarize\"}]}]}",
		capsule,
	))

	t.Run("kimi", func(t *testing.T) {
		var seenBody []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seenBody, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{\"id\":\"resp_cap\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"kimi-k3\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Expanded summary.\"}]}],\"usage\":{\"input_tokens\":10,\"output_tokens\":5,\"total_tokens\":15}}")
		}))
		defer server.Close()

		payload := []byte("{\"model\":\"kimi-k3\",\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"Work\"}]},{\"type\":\"compaction_trigger\"}]}")
		exec := NewKimiExecutor(&config.Config{})
		_, errExec := exec.Execute(context.Background(), &cliproxyauth.Auth{
			ID:         "kimi-9456-capsule-expand",
			Provider:   "kimi",
			Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL},
		}, cliproxyexecutor.Request{Model: "kimi-k3", Payload: payload}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
			CompactionHooks: &cliproxyexecutor.CompactionHooks{
				Compact: func(_ context.Context, _ cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
					return cliproxyexecutor.CompactionHookResponse{Handled: true, SummaryBody: summaryBodyWithCapsule}
				},
			},
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if !bytes.Contains(seenBody, []byte("PRIOR_CAPSULE_MARKER_9456")) || bytes.Contains(seenBody, []byte(capsule)) {
			t.Fatalf("expected capsule to be expanded in Kimi summary request, got: %s", string(seenBody))
		}
	})

	t.Run("meta", func(t *testing.T) {
		var seenBody []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seenBody, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_cap\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"muse-wonder-1.0\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Expanded summary.\"}]}],\"usage\":{\"input_tokens\":10,\"output_tokens\":5,\"total_tokens\":15}}}\n\n")
		}))
		defer server.Close()

		payload := []byte("{\"model\":\"muse-wonder-1.0\",\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"Work\"}]},{\"type\":\"compaction_trigger\"}]}")
		exec := NewMetaExecutor(&config.Config{})
		_, errExec := exec.Execute(context.Background(), &cliproxyauth.Auth{
			ID:         "meta-9456-capsule-expand",
			Provider:   "meta",
			Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL},
		}, cliproxyexecutor.Request{Model: "muse-wonder-1.0", Payload: payload}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
			CompactionHooks: &cliproxyexecutor.CompactionHooks{
				Compact: func(_ context.Context, _ cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
					return cliproxyexecutor.CompactionHookResponse{Handled: true, SummaryBody: summaryBodyWithCapsule}
				},
			},
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if !bytes.Contains(seenBody, []byte("PRIOR_CAPSULE_MARKER_9456")) || bytes.Contains(seenBody, []byte(capsule)) {
			t.Fatalf("expected capsule to be expanded in Meta summary request, got: %s", string(seenBody))
		}
	})

	t.Run("devin", func(t *testing.T) {
		var seenBodies [][]byte
		ctx := devinCompactionContext(devinCompactionTestFrames("Expanded summary.", false, 2), &seenBodies)
		payload := []byte("{\"model\":\"devin/swe-2\",\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"Work\"}]},{\"type\":\"compaction_trigger\"}]}")
		exec := NewDevinExecutor(&config.Config{})
		_, errExec := exec.Execute(ctx, &cliproxyauth.Auth{
			ID:         "devin-9456-capsule-expand",
			Provider:   "devin",
			Attributes: map[string]string{"api_key": "test-devin-key"},
		}, cliproxyexecutor.Request{Model: "devin/swe-2", Payload: payload}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
			CompactionHooks: &cliproxyexecutor.CompactionHooks{
				Compact: func(_ context.Context, _ cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
					return cliproxyexecutor.CompactionHookResponse{Handled: true, SummaryBody: summaryBodyWithCapsule}
				},
			},
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if len(seenBodies) == 0 || !bytes.Contains(seenBodies[0], []byte("PRIOR_CAPSULE_MARKER_9456")) || bytes.Contains(seenBodies[0], []byte(capsule)) {
			t.Fatalf("expected capsule to be expanded in Devin summary request, got %d bodies", len(seenBodies))
		}
	})
}

func TestCompactionSummaryValidationAndUsage_StripsCompactionContextBeforeCallbacks(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "{\"id\":\"msg_nested\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-6\",\"content\":[{\"type\":\"text\",\"text\":\"Regular reply.\"}],\"stop_reason\":\"end_turn\",\"usage\":{\"input_tokens\":5,\"output_tokens\":3}}")
	}))
	defer server.Close()

	authID := "claude-9456-ctx-strip-outer"
	nestedAuthID := "claude-9456-ctx-strip-nested"
	exec := NewClaudeExecutor(&config.Config{})
	nestedDone := make(chan error, 1)
	var transportSawState atomic.Bool
	var usageCtxSawState atomic.Bool

	sink := &compactionCallbackSink{
		onUsage: func(hookCtx context.Context, record coreusage.Record) {
			if record.AuthID != authID {
				return
			}
			if claudeCompactionSummaryStateFromContext(hookCtx) != nil {
				usageCtxSawState.Store(true)
			}
			normalPayload := []byte("{\"model\":\"claude-opus-5-6\",\"max_tokens\":32,\"messages\":[{\"role\":\"user\",\"content\":\"ping\"}]}")
			nestedResp, errNested := exec.Execute(hookCtx, &cliproxyauth.Auth{
				ID:         nestedAuthID,
				Provider:   "claude",
				Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL},
			}, cliproxyexecutor.Request{
				Model:   "claude-opus-5-6",
				Payload: normalPayload,
			}, cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatClaude,
				ResponseFormat:  sdktranslator.FormatClaude,
				OriginalRequest: normalPayload,
			})
			if errNested != nil {
				nestedDone <- errNested
				return
			}
			if gotType := ojson.GetBytesNoCopy(nestedResp.Payload, "type").String(); gotType != "message" {
				nestedDone <- fmt.Errorf("nested response type = %q, want message (payload=%s)", gotType, string(nestedResp.Payload))
				return
			}
			nestedDone <- nil
		},
	}
	coreusage.RegisterNamedPlugin(t.Name(), sink)
	t.Cleanup(func() {
		coreusage.RegisterNamedPlugin(t.Name(), compactionValidationUsageNoop{})
	})

	rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if claudeCompactionSummaryStateFromContext(r.Context()) != nil {
			transportSawState.Store(true)
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	_, _, errRun := runCompactionMode(ctx, exec, &cliproxyauth.Auth{
		ID:         authID,
		Provider:   "claude",
		Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL},
	}, "claude-opus-5-6", false, "")
	if errRun != nil {
		t.Fatalf("outer Execute() error = %v", errRun)
	}
	select {
	case errNested := <-nestedDone:
		if errNested != nil {
			t.Fatalf("nested Execute() via usage callback context failed: %v", errNested)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for nested Execute() from usage callback")
	}
	if transportSawState.Load() {
		t.Fatal("HTTP transport context leaked claudeCompactionSummaryState")
	}
	if usageCtxSawState.Load() {
		t.Fatal("usage plugin context leaked claudeCompactionSummaryState")
	}
}

type compactionCallbackSink struct {
	onUsage func(context.Context, coreusage.Record)
}

func (s *compactionCallbackSink) HandleUsage(ctx context.Context, record coreusage.Record) {
	if s != nil && s.onUsage != nil {
		s.onUsage(ctx, record)
	}
}

func TestCompactionSummaryValidationAndUsage_OpenAICompatNonStringChatContentRejected(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{
			name:    "array_part_bool_text",
			content: "[{\"type\":\"text\",\"text\":false}]",
		},
		{
			name:    "array_part_object_text",
			content: "[{\"type\":\"text\",\"text\":{\"nested\":\"x\"}}]",
		},
		{
			name:    "bool_content",
			content: "false",
		},
		{
			name:    "unknown_image_url_part",
			content: "[{\"type\":\"image_url\",\"image_url\":{\"url\":\"https://example.com/a.png\"}}]",
		},
		{
			name:    "refusal_part",
			content: "[{\"type\":\"refusal\",\"refusal\":\"cannot comply\"}]",
		},
		{
			name:    "uppercase_thinking_part",
			content: "[{\"type\":\"THINKING\",\"thinking\":\"internal\"}]",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, "{\"id\":\"chat_9456_bad\",\"object\":\"chat.completion\",\"created\":1,\"model\":\"deepseek\",\"choices\":[{\"index\":0,\"message\":{\"role\":\"assistant\",\"content\":%s},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}", tc.content)
			}))
			defer server.Close()

			authID := "openai-compat-9456-nonstring-" + tc.name
			capture := registerCompactionUsageCapture(t, authID)
			apiCap := logging.NewDeferredAPICapture()
			ctx := logging.WithDeferredAPICapture(context.Background(), apiCap)
			exec := NewOpenAICompatExecutor("openai-compatibility", &config.Config{})
			_, _, errRun := runCompactionMode(ctx, exec, &cliproxyauth.Auth{
				ID:         authID,
				Provider:   "openai-compatibility",
				Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL + "/v1"},
			}, "deepseek", false, "")
			assertRequestScopedCompaction502(t, errRun)

			rec := requireSingleUsageRecord(t, capture)
			if !rec.Failed || rec.Detail.InputTokens != 10 || rec.Detail.OutputTokens != 5 {
				t.Fatalf("usage record = %+v, want Failed=true with (10, 5)", rec)
			}
			if len(apiCap.ResponseDiagnostics()) == 0 {
				t.Fatal("expected deferred API diagnostic for non-string OpenAI-compat content")
			}
		})
	}
}

func TestCompactionSummaryValidationAndUsage_MetaAddedOnlyAndTierOnlyAcceptedUsage(t *testing.T) {
	t.Run("output_item_added_only_function_call_rejected", func(t *testing.T) {
		sse := strings.Join([]string{
			"event: response.output_item.added",
			"data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"function_call\",\"status\":\"in_progress\",\"call_id\":\"c1\",\"name\":\"read_file\"}}",
			"",
			"event: response.completed",
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_added_only\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"muse-wonder-1.0\",\"output\":[{\"type\":\"message\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Summary text.\"}]}],\"usage\":{\"input_tokens\":14,\"output_tokens\":6,\"total_tokens\":20}}}",
			"",
			"",
		}, "\n")
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sse)
		}))
		defer server.Close()

		authID := "meta-9456-added-only"
		capture := registerCompactionUsageCapture(t, authID)
		exec := NewMetaExecutor(&config.Config{})
		_, _, errRun := runCompactionMode(context.Background(), exec, &cliproxyauth.Auth{
			ID:         authID,
			Provider:   "meta",
			Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL},
		}, "muse-wonder-1.0", false, "")
		assertRequestScopedCompaction502(t, errRun)

		rec := requireSingleUsageRecord(t, capture)
		if !rec.Failed || rec.Detail.InputTokens != 14 || rec.Detail.OutputTokens != 6 {
			t.Fatalf("usage record = %+v, want Failed=true with (14, 6)", rec)
		}
	})

	t.Run("accepted_terminal_tier_only_backfills_response_and_usage_counts", func(t *testing.T) {
		sse := strings.Join([]string{
			"event: response.in_progress",
			"data: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_tier_ok\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":\"muse-wonder-1.0\",\"usage\":{\"input_tokens\":21,\"output_tokens\":8,\"total_tokens\":29,\"input_tokens_details\":{\"cached_tokens\":3},\"output_tokens_details\":{\"reasoning_tokens\":2}}}}",
			"",
			"event: response.completed",
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_tier_ok\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"muse-wonder-1.0\",\"service_tier\":\"priority\",\"output\":[{\"type\":\"message\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Valid summary.\"}]}]}}",
			"",
			"",
		}, "\n")
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sse)
		}))
		defer server.Close()

		authID := "meta-9456-tier-only-accepted"
		capture := registerCompactionUsageCapture(t, authID)
		exec := NewMetaExecutor(&config.Config{})
		resp, _, errRun := runCompactionMode(context.Background(), exec, &cliproxyauth.Auth{
			ID:         authID,
			Provider:   "meta",
			Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL},
		}, "muse-wonder-1.0", false, "")
		if errRun != nil {
			t.Fatalf("Execute() error = %v", errRun)
		}
		if gotIn := ojson.GetBytesNoCopy(resp.Payload, "usage.input_tokens").Int(); gotIn != 21 {
			t.Fatalf("response usage.input_tokens = %d, want 21 (payload=%s)", gotIn, string(resp.Payload))
		}
		if gotOut := ojson.GetBytesNoCopy(resp.Payload, "usage.output_tokens").Int(); gotOut != 8 {
			t.Fatalf("response usage.output_tokens = %d, want 8", gotOut)
		}
		if gotTotal := ojson.GetBytesNoCopy(resp.Payload, "usage.total_tokens").Int(); gotTotal != 29 {
			t.Fatalf("response usage.total_tokens = %d, want 29", gotTotal)
		}
		rec := requireSingleUsageRecord(t, capture)
		if rec.Failed || rec.Detail.InputTokens != 21 || rec.Detail.OutputTokens != 8 || rec.Detail.ResponseServiceTier != "priority" {
			t.Fatalf("usage record = %+v, want Failed=false input=21 output=8 tier=priority", rec)
		}
	})
}

func TestCompactionSummaryValidationAndUsage_ApplyPatchMetaAndDevin(t *testing.T) {
	const pluginSummaryBody = "{\"model\":\"m\",\"tools\":[{\"type\":\"custom\",\"name\":\"apply_patch\",\"description\":\"patch\"}],\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"Summarize\"}]}]}"

	t.Run("meta_early_bridge_error_still_collects_later_completed_usage", func(t *testing.T) {
		sse := strings.Join([]string{
			"event: response.output_item.done",
			"data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"function_call\",\"status\":\"completed\",\"call_id\":\"call_ap\",\"name\":\"apply_patch\",\"arguments\":\"{not-json\"}}",
			"",
			"event: response.completed",
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_meta_ap\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"muse-wonder-1.0\",\"output\":[],\"usage\":{\"input_tokens\":23,\"output_tokens\":11,\"total_tokens\":34}}}",
			"",
			"",
		}, "\n")
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sse)
		}))
		defer server.Close()

		authID := "meta-9456-apply-patch"
		capture := registerCompactionUsageCapture(t, authID)
		apiCap := logging.NewDeferredAPICapture()
		ctx := logging.WithDeferredAPICapture(context.Background(), apiCap)
		payload := []byte("{\"model\":\"muse-wonder-1.0\",\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"Work\"}]},{\"type\":\"compaction_trigger\"}]}")
		exec := NewMetaExecutor(&config.Config{})
		_, errExec := exec.Execute(ctx, &cliproxyauth.Auth{
			ID:         authID,
			Provider:   "meta",
			Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL},
		}, cliproxyexecutor.Request{Model: "muse-wonder-1.0", Payload: payload}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
			CompactionHooks: &cliproxyexecutor.CompactionHooks{
				Compact: func(_ context.Context, _ cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
					return cliproxyexecutor.CompactionHookResponse{Handled: true, SummaryBody: []byte(pluginSummaryBody)}
				},
			},
		})
		assertRequestScopedCompaction502(t, errExec)
		rec := requireSingleUsageRecord(t, capture)
		if !rec.Failed || rec.Detail.InputTokens != 23 || rec.Detail.OutputTokens != 11 {
			t.Fatalf("usage record = %+v, want Failed=true with (23, 11)", rec)
		}
		if len(apiCap.ResponseDiagnostics()) == 0 {
			t.Fatal("expected deferred API diagnostic for Meta apply_patch bridge failure")
		}
	})

	t.Run("devin_legacy_invalid_json_str_records_502_diagnostic_and_failed_usage", func(t *testing.T) {
		var buf bytes.Buffer
		var tcInner []byte
		tcInner = protowire.AppendTag(tcInner, 1, protowire.BytesType)
		tcInner = protowire.AppendString(tcInner, "call_ap_9456")
		tcInner = protowire.AppendTag(tcInner, 2, protowire.BytesType)
		tcInner = protowire.AppendString(tcInner, "apply_patch")
		tcInner = protowire.AppendTag(tcInner, 4, protowire.BytesType)
		tcInner = protowire.AppendString(tcInner, "{not-json")
		tcInner = protowire.AppendTag(tcInner, 5, protowire.BytesType)
		tcInner = protowire.AppendString(tcInner, "invalid character")
		var tcFrame []byte
		tcFrame = protowire.AppendTag(tcFrame, 6, protowire.BytesType)
		tcFrame = protowire.AppendBytes(tcFrame, tcInner)
		buf.Write(helps.WrapConnectEnvelope(tcFrame))

		var usageInner []byte
		usageInner = protowire.AppendTag(usageInner, 2, protowire.VarintType)
		usageInner = protowire.AppendVarint(usageInner, 25)
		usageInner = protowire.AppendTag(usageInner, 3, protowire.VarintType)
		usageInner = protowire.AppendVarint(usageInner, 9)
		var usageFrame []byte
		usageFrame = protowire.AppendTag(usageFrame, 7, protowire.BytesType)
		usageFrame = protowire.AppendBytes(usageFrame, usageInner)
		buf.Write(helps.WrapConnectEnvelope(usageFrame))
		buf.Write(helps.WrapConnectEnvelopeWithFlag(helps.ConnectFlagEndStream, []byte("{}")))

		mockRT := roundTripperFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/connect+proto"}},
				Body:       io.NopCloser(bytes.NewReader(buf.Bytes())),
			}, nil
		})
		authID := "devin-9456-apply-patch-legacy"
		capture := registerCompactionUsageCapture(t, authID)
		apiCap := logging.NewDeferredAPICapture()
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(mockRT))
		ctx = logging.WithDeferredAPICapture(ctx, apiCap)

		payload := []byte("{\"model\":\"devin/swe-2\",\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"Work\"}]},{\"type\":\"compaction_trigger\"}]}")
		exec := NewDevinExecutor(&config.Config{})
		_, errExec := exec.Execute(ctx, &cliproxyauth.Auth{
			ID:         authID,
			Provider:   "devin",
			Attributes: map[string]string{"api_key": "test-devin-key"},
		}, cliproxyexecutor.Request{Model: "devin/swe-2", Payload: payload}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: payload,
			CompactionHooks: &cliproxyexecutor.CompactionHooks{
				Compact: func(_ context.Context, _ cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
					return cliproxyexecutor.CompactionHookResponse{Handled: true, SummaryBody: []byte(pluginSummaryBody)}
				},
			},
		})
		assertRequestScopedCompaction502(t, errExec)
		rec := requireSingleUsageRecord(t, capture)
		if !rec.Failed || rec.Detail.InputTokens != 25 || rec.Detail.OutputTokens != 9 {
			t.Fatalf("usage record = %+v, want Failed=true with (25, 9)", rec)
		}
		if len(apiCap.ResponseDiagnostics()) == 0 {
			t.Fatal("expected deferred API diagnostic for Devin apply_patch consume failure")
		}
	})
}

func TestCompactionSummaryValidationAndUsage_KimiServiceTierDoesNotShadowTopLevelUsage(t *testing.T) {
	cases := []struct {
		name  string
		reply string
	}{
		{
			name:  "null_nested_usage_with_service_tier",
			reply: "{\"id\":\"resp_k1\",\"object\":\"response\",\"status\":\"incomplete\",\"model\":\"kimi-k3\",\"service_tier\":\"priority\",\"response\":{\"usage\":null,\"service_tier\":\"priority\"},\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Partial\"}]}],\"usage\":{\"input_tokens\":31,\"output_tokens\":12,\"total_tokens\":43}}",
		},
		{
			name:  "empty_nested_usage_with_service_tier",
			reply: "{\"id\":\"resp_k2\",\"object\":\"response\",\"status\":\"incomplete\",\"model\":\"kimi-k3\",\"service_tier\":\"priority\",\"response\":{\"usage\":{},\"service_tier\":\"priority\"},\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Partial\"}]}],\"usage\":{\"input_tokens\":31,\"output_tokens\":12,\"total_tokens\":43}}",
		},
		{
			name:  "empty_nested_usage_with_prompt_cache_retention",
			reply: "{\"id\":\"resp_k3\",\"object\":\"response\",\"status\":\"incomplete\",\"model\":\"kimi-k3\",\"service_tier\":\"priority\",\"prompt_cache_retention\":\"24h\",\"response\":{\"usage\":{},\"service_tier\":\"priority\",\"prompt_cache_retention\":\"24h\"},\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Partial\"}]}],\"usage\":{\"input_tokens\":31,\"output_tokens\":12,\"total_tokens\":43}}",
		},
		{
			name:  "zero_ttl_30m_nested_usage_does_not_shadow_top_level",
			reply: "{\"id\":\"resp_k4\",\"object\":\"response\",\"status\":\"incomplete\",\"model\":\"kimi-k3\",\"service_tier\":\"priority\",\"response\":{\"service_tier\":\"priority\",\"usage\":{\"input_tokens_details\":{\"cache_write_tokens_details\":{\"ttl_30m_tokens\":0}}}},\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Partial\"}]}],\"usage\":{\"input_tokens\":31,\"output_tokens\":12,\"total_tokens\":43}}",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.reply)
			}))
			defer server.Close()

			authID := "kimi-9456-tier-shadow-" + tc.name
			capture := registerCompactionUsageCapture(t, authID)
			exec := NewKimiExecutor(&config.Config{})
			_, _, errRun := runCompactionMode(context.Background(), exec, &cliproxyauth.Auth{
				ID:         authID,
				Provider:   "kimi",
				Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL},
			}, "kimi-k3", false, "")
			assertRequestScopedCompaction502(t, errRun)

			rec := requireSingleUsageRecord(t, capture)
			if !rec.Failed || rec.Detail.InputTokens != 31 || rec.Detail.OutputTokens != 12 || rec.Detail.ResponseServiceTier != "priority" {
				t.Fatalf("usage record = %+v, want Failed=true input=31 output=12 tier=priority", rec)
			}
		})
	}
}

func TestCompactionSummaryValidationAndUsage_StripsCompactionContextAllExecutors(t *testing.T) {
	t.Run("openai-compat", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{\"id\":\"chat_ctx\",\"object\":\"chat.completion\",\"created\":1,\"model\":\"deepseek\",\"choices\":[{\"index\":0,\"message\":{\"role\":\"assistant\",\"content\":\"Summary.\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":3,\"total_tokens\":8}}")
		}))
		defer server.Close()

		var transportLeaked atomic.Bool
		var usageLeaked atomic.Bool
		authID := "openai-compat-9456-ctx-strip"
		done := make(chan struct{}, 1)
		coreusage.RegisterNamedPlugin(t.Name(), &compactionCallbackSink{
			onUsage: func(hookCtx context.Context, record coreusage.Record) {
				if record.AuthID != authID {
					return
				}
				if openAICompatCompactionSummaryStateFromContext(hookCtx) != nil {
					usageLeaked.Store(true)
				}
				select {
				case done <- struct{}{}:
				default:
				}
			},
		})
		t.Cleanup(func() { coreusage.RegisterNamedPlugin(t.Name(), compactionValidationUsageNoop{}) })

		rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if openAICompatCompactionSummaryStateFromContext(r.Context()) != nil {
				transportLeaked.Store(true)
			}
			return http.DefaultTransport.RoundTrip(r)
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec := NewOpenAICompatExecutor("openai-compatibility", &config.Config{})
		if _, _, errRun := runCompactionMode(ctx, exec, &cliproxyauth.Auth{
			ID:         authID,
			Provider:   "openai-compatibility",
			Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL + "/v1"},
		}, "deepseek", false, ""); errRun != nil {
			t.Fatalf("Execute() error = %v", errRun)
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for usage callback")
		}
		if transportLeaked.Load() || usageLeaked.Load() {
			t.Fatalf("context leaked compaction state (transport=%v, usage=%v)", transportLeaked.Load(), usageLeaked.Load())
		}
	})

	t.Run("kimi", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{\"id\":\"resp_ctx\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"kimi-k3\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Summary.\"}]}],\"usage\":{\"input_tokens\":5,\"output_tokens\":3,\"total_tokens\":8}}")
		}))
		defer server.Close()

		var transportLeaked atomic.Bool
		var usageLeaked atomic.Bool
		authID := "kimi-9456-ctx-strip"
		done := make(chan struct{}, 1)
		coreusage.RegisterNamedPlugin(t.Name(), &compactionCallbackSink{
			onUsage: func(hookCtx context.Context, record coreusage.Record) {
				if record.AuthID != authID {
					return
				}
				if kimiCompactionSummaryStateFromContext(hookCtx) != nil {
					usageLeaked.Store(true)
				}
				select {
				case done <- struct{}{}:
				default:
				}
			},
		})
		t.Cleanup(func() { coreusage.RegisterNamedPlugin(t.Name(), compactionValidationUsageNoop{}) })

		rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if kimiCompactionSummaryStateFromContext(r.Context()) != nil {
				transportLeaked.Store(true)
			}
			return http.DefaultTransport.RoundTrip(r)
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec := NewKimiExecutor(&config.Config{})
		if _, _, errRun := runCompactionMode(ctx, exec, &cliproxyauth.Auth{
			ID:         authID,
			Provider:   "kimi",
			Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL},
		}, "kimi-k3", false, ""); errRun != nil {
			t.Fatalf("Execute() error = %v", errRun)
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for usage callback")
		}
		if transportLeaked.Load() || usageLeaked.Load() {
			t.Fatalf("context leaked compaction state (transport=%v, usage=%v)", transportLeaked.Load(), usageLeaked.Load())
		}
	})

	t.Run("meta", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_ctx\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"muse-wonder-1.0\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Summary.\"}]}],\"usage\":{\"input_tokens\":5,\"output_tokens\":3,\"total_tokens\":8}}}\n\n")
		}))
		defer server.Close()

		var transportLeaked atomic.Bool
		var usageLeaked atomic.Bool
		authID := "meta-9456-ctx-strip"
		done := make(chan struct{}, 1)
		coreusage.RegisterNamedPlugin(t.Name(), &compactionCallbackSink{
			onUsage: func(hookCtx context.Context, record coreusage.Record) {
				if record.AuthID != authID {
					return
				}
				if metaCompactionSummaryStateFromContext(hookCtx) != nil {
					usageLeaked.Store(true)
				}
				select {
				case done <- struct{}{}:
				default:
				}
			},
		})
		t.Cleanup(func() { coreusage.RegisterNamedPlugin(t.Name(), compactionValidationUsageNoop{}) })

		rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if metaCompactionSummaryStateFromContext(r.Context()) != nil {
				transportLeaked.Store(true)
			}
			return http.DefaultTransport.RoundTrip(r)
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec := NewMetaExecutor(&config.Config{})
		if _, _, errRun := runCompactionMode(ctx, exec, &cliproxyauth.Auth{
			ID:         authID,
			Provider:   "meta",
			Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL},
		}, "muse-wonder-1.0", false, ""); errRun != nil {
			t.Fatalf("Execute() error = %v", errRun)
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for usage callback")
		}
		if transportLeaked.Load() || usageLeaked.Load() {
			t.Fatalf("context leaked compaction state (transport=%v, usage=%v)", transportLeaked.Load(), usageLeaked.Load())
		}
	})

	t.Run("devin", func(t *testing.T) {
		var transportLeaked atomic.Bool
		var usageLeaked atomic.Bool
		authID := "devin-9456-ctx-strip"
		done := make(chan struct{}, 1)
		coreusage.RegisterNamedPlugin(t.Name(), &compactionCallbackSink{
			onUsage: func(hookCtx context.Context, record coreusage.Record) {
				if record.AuthID != authID {
					return
				}
				if devinCompactionSummaryStateFromContext(hookCtx) != nil {
					usageLeaked.Store(true)
				}
				select {
				case done <- struct{}{}:
				default:
				}
			},
		})
		t.Cleanup(func() { coreusage.RegisterNamedPlugin(t.Name(), compactionValidationUsageNoop{}) })

		frames := devinCompactionTestFrames("Summary.", false, 2)
		rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if devinCompactionSummaryStateFromContext(r.Context()) != nil {
				transportLeaked.Store(true)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/connect+proto"}},
				Body:       io.NopCloser(bytes.NewReader(frames)),
			}, nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
		exec := NewDevinExecutor(&config.Config{})
		if _, _, errRun := runCompactionMode(ctx, exec, &cliproxyauth.Auth{
			ID:         authID,
			Provider:   "devin",
			Attributes: map[string]string{"api_key": "test-devin-key"},
		}, "devin/swe-2", false, ""); errRun != nil {
			t.Fatalf("Execute() error = %v", errRun)
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for usage callback")
		}
		if transportLeaked.Load() || usageLeaked.Load() {
			t.Fatalf("context leaked compaction state (transport=%v, usage=%v)", transportLeaked.Load(), usageLeaked.Load())
		}
	})
}

func TestCompactionSummaryValidationAndUsage_OpenAICompatMultiChoiceNonStringRejected(t *testing.T) {
	cases := []struct {
		name  string
		reply string
	}{
		{
			name:  "second_choice_non_string_text",
			reply: "{\"id\":\"chat_multi_1\",\"object\":\"chat.completion\",\"created\":1,\"model\":\"deepseek\",\"choices\":[{\"index\":0,\"message\":{\"role\":\"assistant\",\"content\":\"Part one\"},\"finish_reason\":\"stop\"},{\"index\":1,\"message\":{\"role\":\"assistant\",\"content\":[{\"type\":\"text\",\"text\":false}]},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":4,\"total_tokens\":15}}",
		},
		{
			name:  "second_choice_truncated_length",
			reply: "{\"id\":\"chat_multi_2\",\"object\":\"chat.completion\",\"created\":1,\"model\":\"deepseek\",\"choices\":[{\"index\":0,\"message\":{\"role\":\"assistant\",\"content\":\"Part one\"},\"finish_reason\":\"stop\"},{\"index\":1,\"message\":{\"role\":\"assistant\",\"content\":\"Part two truncated\"},\"finish_reason\":\"length\"}],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":4,\"total_tokens\":15}}",
		},
		{
			name:  "second_choice_explicit_null_content_with_first_choice_text",
			reply: "{\"id\":\"chat_multi_3\",\"object\":\"chat.completion\",\"created\":1,\"model\":\"deepseek\",\"choices\":[{\"index\":0,\"message\":{\"role\":\"assistant\",\"content\":\"Valid text\"},\"finish_reason\":\"stop\"},{\"index\":1,\"message\":{\"role\":\"assistant\",\"content\":null},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":4,\"total_tokens\":15}}",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.reply)
			}))
			defer server.Close()

			authID := "openai-compat-9456-multichoice-" + tc.name
			capture := registerCompactionUsageCapture(t, authID)
			apiCap := logging.NewDeferredAPICapture()
			ctx := logging.WithDeferredAPICapture(context.Background(), apiCap)
			exec := NewOpenAICompatExecutor("openai-compatibility", &config.Config{})
			_, _, errRun := runCompactionMode(ctx, exec, &cliproxyauth.Auth{
				ID:         authID,
				Provider:   "openai-compatibility",
				Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL + "/v1"},
			}, "deepseek", false, "")
			assertRequestScopedCompaction502(t, errRun)

			rec := requireSingleUsageRecord(t, capture)
			if !rec.Failed || rec.Detail.InputTokens != 11 || rec.Detail.OutputTokens != 4 {
				t.Fatalf("usage record = %+v, want Failed=true with (11, 4)", rec)
			}
			if len(apiCap.ResponseDiagnostics()) == 0 {
				t.Fatal("expected deferred API diagnostic for multi-choice rejection")
			}
		})
	}
}

func TestCompactionSummaryValidationAndUsage_MetaTerminalCacheRetentionPreservesTokens(t *testing.T) {
	t.Run("accepted_terminal_service_tier_cache_retention_and_zero_ttl_preserves_modality_tokens", func(t *testing.T) {
		sse := strings.Join([]string{
			"event: response.in_progress",
			"data: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_cache_ok\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":\"muse-wonder-1.0\",\"usage\":{\"input_tokens\":27,\"output_tokens\":10,\"total_tokens\":37,\"input_tokens_details\":{\"cached_tokens\":4,\"text_tokens\":23,\"cache_write_tokens_details\":{\"ttl_30m_tokens\":7}},\"output_tokens_details\":{\"text_tokens\":10}}}}",
			"",
			"event: response.completed",
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_cache_ok\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"muse-wonder-1.0\",\"service_tier\":\"priority\",\"prompt_cache_retention\":\"24h\",\"usage\":{\"input_tokens_details\":{\"cache_write_tokens_details\":{\"ttl_30m_tokens\":0}}},\"output\":[{\"type\":\"message\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Valid summary.\"}]}]}}",
			"",
			"",
		}, "\n")
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sse)
		}))
		defer server.Close()

		authID := "meta-9456-cache-retention-accepted"
		capture := registerCompactionUsageCapture(t, authID)
		exec := NewMetaExecutor(&config.Config{})
		resp, _, errRun := runCompactionMode(context.Background(), exec, &cliproxyauth.Auth{
			ID:         authID,
			Provider:   "meta",
			Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL},
		}, "muse-wonder-1.0", false, "")
		if errRun != nil {
			t.Fatalf("Execute() error = %v", errRun)
		}
		if gotIn := ojson.GetBytesNoCopy(resp.Payload, "usage.input_tokens").Int(); gotIn != 27 {
			t.Fatalf("response usage.input_tokens = %d, want 27 (payload=%s)", gotIn, string(resp.Payload))
		}
		if gotOut := ojson.GetBytesNoCopy(resp.Payload, "usage.output_tokens").Int(); gotOut != 10 {
			t.Fatalf("response usage.output_tokens = %d, want 10", gotOut)
		}
		rec := requireSingleUsageRecord(t, capture)
		if rec.Failed || rec.Detail.InputTokens != 27 || rec.Detail.OutputTokens != 10 || rec.Detail.ResponseServiceTier != "priority" {
			t.Fatalf("usage record = %+v, want Failed=false input=27 output=10 tier=priority", rec)
		}
		if rec.Detail.TextInputTokens == nil || *rec.Detail.TextInputTokens != 23 {
			t.Fatalf("TextInputTokens = %v, want 23", rec.Detail.TextInputTokens)
		}
		if rec.Detail.TextOutputTokens == nil || *rec.Detail.TextOutputTokens != 10 {
			t.Fatalf("TextOutputTokens = %v, want 10", rec.Detail.TextOutputTokens)
		}
		if rec.Detail.CacheCreation30mTokens == nil || *rec.Detail.CacheCreation30mTokens != 7 {
			t.Fatalf("CacheCreation30mTokens = %v, want 7", rec.Detail.CacheCreation30mTokens)
		}
		if rec.Detail.CacheDetails == nil || rec.Detail.CacheDetails.Retention != "24h" ||
			rec.Detail.CacheDetails.Ephemeral30mInputTokens == nil || *rec.Detail.CacheDetails.Ephemeral30mInputTokens != 7 {
			t.Fatalf("CacheDetails = %+v, want Retention=24h and Ephemeral30mInputTokens=7", rec.Detail.CacheDetails)
		}
	})

	t.Run("rejected_terminal_service_tier_cache_retention_and_zero_ttl_preserves_modality_tokens", func(t *testing.T) {
		sse := strings.Join([]string{
			"event: response.in_progress",
			"data: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_cache_inc\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":\"muse-wonder-1.0\",\"usage\":{\"input_tokens\":27,\"output_tokens\":10,\"total_tokens\":37,\"input_tokens_details\":{\"cached_tokens\":4,\"text_tokens\":23,\"cache_write_tokens_details\":{\"ttl_30m_tokens\":7}},\"output_tokens_details\":{\"text_tokens\":10}}}}",
			"",
			"event: response.incomplete",
			"data: {\"type\":\"response.incomplete\",\"response\":{\"id\":\"resp_cache_inc\",\"object\":\"response\",\"status\":\"incomplete\",\"model\":\"muse-wonder-1.0\",\"service_tier\":\"priority\",\"prompt_cache_retention\":\"24h\",\"usage\":{\"input_tokens_details\":{\"cache_write_tokens_details\":{\"ttl_30m_tokens\":0}}},\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Partial\"}]}]}}",
			"",
			"",
		}, "\n")
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, sse)
		}))
		defer server.Close()

		authID := "meta-9456-cache-retention-rejected"
		capture := registerCompactionUsageCapture(t, authID)
		exec := NewMetaExecutor(&config.Config{})
		_, _, errRun := runCompactionMode(context.Background(), exec, &cliproxyauth.Auth{
			ID:         authID,
			Provider:   "meta",
			Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL},
		}, "muse-wonder-1.0", false, "")
		assertRequestScopedCompaction502(t, errRun)

		rec := requireSingleUsageRecord(t, capture)
		if !rec.Failed || rec.Detail.InputTokens != 27 || rec.Detail.OutputTokens != 10 || rec.Detail.ResponseServiceTier != "priority" {
			t.Fatalf("usage record = %+v, want Failed=true input=27 output=10 tier=priority", rec)
		}
		if rec.Detail.TextInputTokens == nil || *rec.Detail.TextInputTokens != 23 {
			t.Fatalf("TextInputTokens = %v, want 23", rec.Detail.TextInputTokens)
		}
		if rec.Detail.TextOutputTokens == nil || *rec.Detail.TextOutputTokens != 10 {
			t.Fatalf("TextOutputTokens = %v, want 10", rec.Detail.TextOutputTokens)
		}
		if rec.Detail.CacheCreation30mTokens == nil || *rec.Detail.CacheCreation30mTokens != 7 {
			t.Fatalf("CacheCreation30mTokens = %v, want 7", rec.Detail.CacheCreation30mTokens)
		}
		if rec.Detail.CacheDetails == nil || rec.Detail.CacheDetails.Retention != "24h" ||
			rec.Detail.CacheDetails.Ephemeral30mInputTokens == nil || *rec.Detail.CacheDetails.Ephemeral30mInputTokens != 7 {
			t.Fatalf("CacheDetails = %+v, want Retention=24h and Ephemeral30mInputTokens=7", rec.Detail.CacheDetails)
		}
	})
}

func TestCompactionSummaryValidationAndUsage_DevinApplyPatchConsumeAndTranslationExits(t *testing.T) {
	const pluginSummaryBody = "{\"model\":\"m\",\"tools\":[{\"type\":\"custom\",\"name\":\"apply_patch\",\"description\":\"patch\"}],\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"Summarize\"}]}]}"
	triggerPayload := []byte("{\"model\":\"devin/swe-2\",\"input\":[{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"Work\"}]},{\"type\":\"compaction_trigger\"}]}")

	t.Run("has_patch_activity_early_eof_consume_error", func(t *testing.T) {
		var buf bytes.Buffer
		var tcInner []byte
		tcInner = protowire.AppendTag(tcInner, 1, protowire.BytesType)
		tcInner = protowire.AppendString(tcInner, "call_ap_eof")
		tcInner = protowire.AppendTag(tcInner, 2, protowire.BytesType)
		tcInner = protowire.AppendString(tcInner, "apply_patch")
		tcInner = protowire.AppendTag(tcInner, 3, protowire.BytesType)
		tcInner = protowire.AppendString(tcInner, "{\"input\":\"*** Begin Patch\"}")
		var tcFrame []byte
		tcFrame = protowire.AppendTag(tcFrame, 6, protowire.BytesType)
		tcFrame = protowire.AppendBytes(tcFrame, tcInner)
		buf.Write(helps.WrapConnectEnvelope(tcFrame))

		var usageInner []byte
		usageInner = protowire.AppendTag(usageInner, 2, protowire.VarintType)
		usageInner = protowire.AppendVarint(usageInner, 28)
		usageInner = protowire.AppendTag(usageInner, 3, protowire.VarintType)
		usageInner = protowire.AppendVarint(usageInner, 7)
		var usageFrame []byte
		usageFrame = protowire.AppendTag(usageFrame, 7, protowire.BytesType)
		usageFrame = protowire.AppendBytes(usageFrame, usageInner)
		buf.Write(helps.WrapConnectEnvelope(usageFrame))
		// Omit EndStream envelope so ConsumeDevinConnectStream fails with HasPatchActivity().

		mockRT := roundTripperFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/connect+proto"}},
				Body:       io.NopCloser(bytes.NewReader(buf.Bytes())),
			}, nil
		})
		authID := "devin-9456-apply-patch-eof"
		capture := registerCompactionUsageCapture(t, authID)
		apiCap := logging.NewDeferredAPICapture()
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(mockRT))
		ctx = logging.WithDeferredAPICapture(ctx, apiCap)

		exec := NewDevinExecutor(&config.Config{})
		_, errExec := exec.Execute(ctx, &cliproxyauth.Auth{
			ID:         authID,
			Provider:   "devin",
			Attributes: map[string]string{"api_key": "test-devin-key"},
		}, cliproxyexecutor.Request{Model: "devin/swe-2", Payload: triggerPayload}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: triggerPayload,
			CompactionHooks: &cliproxyexecutor.CompactionHooks{
				Compact: func(_ context.Context, _ cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
					return cliproxyexecutor.CompactionHookResponse{Handled: true, SummaryBody: []byte(pluginSummaryBody)}
				},
			},
		})
		assertRequestScopedCompaction502(t, errExec)
		rec := requireSingleUsageRecord(t, capture)
		if !rec.Failed || rec.Detail.InputTokens != 28 || rec.Detail.OutputTokens != 7 {
			t.Fatalf("usage record = %+v, want Failed=true with (28, 7)", rec)
		}
		if len(apiCap.ResponseDiagnostics()) == 0 {
			t.Fatal("expected deferred API diagnostic for Devin HasPatchActivity EOF failure")
		}
	})

	t.Run("translation_error_invalid_apply_patch_args_wrapper", func(t *testing.T) {
		var buf bytes.Buffer
		var tcInner []byte
		tcInner = protowire.AppendTag(tcInner, 1, protowire.BytesType)
		tcInner = protowire.AppendString(tcInner, "call_ap_trans")
		tcInner = protowire.AppendTag(tcInner, 2, protowire.BytesType)
		tcInner = protowire.AppendString(tcInner, "apply_patch")
		tcInner = protowire.AppendTag(tcInner, 3, protowire.BytesType)
		tcInner = protowire.AppendString(tcInner, "{\"wrong_field\":123}")
		var tcFrame []byte
		tcFrame = protowire.AppendTag(tcFrame, 6, protowire.BytesType)
		tcFrame = protowire.AppendBytes(tcFrame, tcInner)
		buf.Write(helps.WrapConnectEnvelope(tcFrame))

		var usageInner []byte
		usageInner = protowire.AppendTag(usageInner, 2, protowire.VarintType)
		usageInner = protowire.AppendVarint(usageInner, 29)
		usageInner = protowire.AppendTag(usageInner, 3, protowire.VarintType)
		usageInner = protowire.AppendVarint(usageInner, 8)
		var usageFrame []byte
		usageFrame = protowire.AppendTag(usageFrame, 7, protowire.BytesType)
		usageFrame = protowire.AppendBytes(usageFrame, usageInner)
		buf.Write(helps.WrapConnectEnvelope(usageFrame))
		buf.Write(helps.WrapConnectEnvelopeWithFlag(helps.ConnectFlagEndStream, []byte("{}")))

		mockRT := roundTripperFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/connect+proto"}},
				Body:       io.NopCloser(bytes.NewReader(buf.Bytes())),
			}, nil
		})
		authID := "devin-9456-apply-patch-translation"
		capture := registerCompactionUsageCapture(t, authID)
		apiCap := logging.NewDeferredAPICapture()
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(mockRT))
		ctx = logging.WithDeferredAPICapture(ctx, apiCap)

		exec := NewDevinExecutor(&config.Config{})
		_, errExec := exec.Execute(ctx, &cliproxyauth.Auth{
			ID:         authID,
			Provider:   "devin",
			Attributes: map[string]string{"api_key": "test-devin-key"},
		}, cliproxyexecutor.Request{Model: "devin/swe-2", Payload: triggerPayload}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			ResponseFormat:  sdktranslator.FormatOpenAIResponse,
			OriginalRequest: triggerPayload,
			CompactionHooks: &cliproxyexecutor.CompactionHooks{
				Compact: func(_ context.Context, _ cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
					return cliproxyexecutor.CompactionHookResponse{Handled: true, SummaryBody: []byte(pluginSummaryBody)}
				},
			},
		})
		assertRequestScopedCompaction502(t, errExec)
		rec := requireSingleUsageRecord(t, capture)
		if !rec.Failed || rec.Detail.InputTokens != 29 || rec.Detail.OutputTokens != 8 {
			t.Fatalf("usage record = %+v, want Failed=true with (29, 8)", rec)
		}
		if len(apiCap.ResponseDiagnostics()) == 0 {
			t.Fatal("expected deferred API diagnostic for Devin apply_patch translation failure")
		}
	})
}
