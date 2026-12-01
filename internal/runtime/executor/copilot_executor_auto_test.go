package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	x "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	tr "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

type copilotAutoUsageSink func(usage.Record)

func (s copilotAutoUsageSink) HandleUsage(_ context.Context, rec usage.Record) { s(rec) }

func TestCopilotAutoPlanFormatPayloadAndUsage(t *testing.T) {
	const model = "gpt-5.1-codex"
	const sessionToken = "private-inference-token-0123456789"
	const stateToken = "private-rl-token-0123456789"
	var meta copilot.AutoMetadata
	if err := json.Unmarshal([]byte(`{"default_tier":"balance","tiers":[{"id":"balance","status":{"enabled":true}}]}`), &meta); err != nil {
		t.Fatal(err)
	}
	auth := copilotTestAuth(t, t.Name(), model, copilot.Responses)
	auth.CopilotCatalog = auth.CopilotCatalog.WithAuto(meta)
	expires := time.Now().Add(time.Hour).Unix()
	var autoCalls, inferenceCalls int
	ctx, ginCtx := copilotLoggingTestContext(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var reply string
		switch req.URL.Path {
		case "/auto":
			autoCalls++
			reply = fmt.Sprintf(`{"selected_model":{"id":%q,"supported_endpoints":["/responses"]},"session_token":%q,"expires_at":%d,"hydra_rl_multi_turn":{"state_token":%q}}`, model, sessionToken, expires, stateToken)
		case copilot.Responses:
			inferenceCalls++
			body, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			wire := ojson.ParseBytes(body)
			if wire.Get("model").String() != model || wire.Get("max_output_tokens").Int() != 512 || wire.Get("tools").Exists() || wire.Get("input.0.role").String() != "user" {
				t.Errorf("unexpected final payload %s", body)
			}
			if req.Header.Get("Copilot-Session-Token") != sessionToken || strings.Contains(string(body), stateToken) {
				t.Error("invalid token placement on inference")
			}
			reply = fmt.Sprintf(`{"id":"resp","object":"response","status":"completed","model":%q,"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":11,"input_tokens_details":{"cached_tokens":4},"output_tokens":2}}`, model)
		default:
			return nil, fmt.Errorf("unexpected endpoint %s", req.URL.Path)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(reply)), Request: req}, nil
	}))
	cfg := &config.Config{SDKConfig: config.SDKConfig{RequestLog: true}}
	modelRule := []config.PayloadModelRule{{Name: copilot.FusionStandardModel}}
	cfg.Payload.Override = []config.PayloadRule{{Models: modelRule, Params: map[string]any{"max_output_tokens": 512}}}
	cfg.Payload.Filter = []config.PayloadFilterRule{{Models: modelRule, Params: []string{"tools"}}}
	e := NewCopilotExecutor(cfg)
	req := x.Request{Model: copilot.FusionStandardModel, Payload: []byte(`{"model":"copilot/fusion-standard","messages":[{"role":"user","content":"hello"}]}`)}
	requestOpts := x.Options{SourceFormat: tr.FormatOpenAI, Headers: http.Header{"X-Session-Id": {"session"}, "Idempotency-Key": {"first"}}}
	opts, err := e.PlanRequestRoute(ctx, auth, req, requestOpts, false)
	if err != nil || autoCalls != 1 || e.RequestToFormat(req, opts) != tr.FormatOpenAIResponse {
		t.Fatalf("route planning requests=%d format=%q err=%v", autoCalls, e.RequestToFormat(req, opts), err)
	}
	// Both deliveries reach the planner before either reaches inference.
	if _, err = e.PlanRequestRoute(ctx, auth, req, requestOpts, false); err != nil || autoCalls != 1 {
		t.Fatalf("duplicate preview: selections=%d err=%v", autoCalls, err)
	}
	records := make(chan usage.Record, 1)
	sink := t.Name()
	usage.RegisterNamedPlugin(sink, copilotAutoUsageSink(func(rec usage.Record) {
		if rec.AuthID == auth.ID {
			records <- rec
		}
	}))
	t.Cleanup(func() { usage.RegisterNamedPlugin(sink, copilotAutoUsageSink(func(usage.Record) {})) })
	n := helps.PayloadConfigEvaluationCount()
	if _, err = e.Execute(ctx, auth, req, opts); err != nil || autoCalls != 1 || inferenceCalls != 1 || helps.PayloadConfigEvaluationCount() != n+1 {
		t.Fatalf("execution selections=%d inferences=%d err=%v", autoCalls, inferenceCalls, err)
	}
	select {
	case rec := <-records:
		if rec.Model != model || rec.ResponseModel != model || rec.Detail.CachedTokens != 4 {
			t.Fatalf("usage model=%s response_model=%s cached_tokens=%d", rec.Model, rec.ResponseModel, rec.Detail.CachedTokens)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("missing usage record")
	}
	rawRequest, _ := ginCtx.Get("API_REQUEST")
	requestLog, _ := rawRequest.([]byte)
	responseLog, _ := readCapturedAPIResponse(ginCtx)
	if strings.Contains(string(requestLog)+string(responseLog), sessionToken) || strings.Contains(string(requestLog)+string(responseLog), stateToken) ||
		!strings.Contains(string(requestLog), "Copilot-Session-Token: [REDACTED]") {
		t.Fatal("request log did not redact the Auto tokens")
	}
}

func TestCopilotPlanLookupLogs(t *testing.T) {
	logger := log.StandardLogger()
	oldLevel, oldOutput := logger.GetLevel(), logger.Out
	oldHooks := logger.ReplaceHooks(make(log.LevelHooks))
	logger.SetOutput(io.Discard)
	hook := logtest.NewLocal(logger)
	t.Cleanup(func() {
		logger.SetLevel(oldLevel)
		logger.SetOutput(oldOutput)
		logger.ReplaceHooks(oldHooks)
	})
	const requestID = "01900000-0000-7000-8000-0000abcd1234"
	const scores = `{"reasoning":0.5,"code_gen":0,"debugging":0.1,"tool_use":0.2}`
	const model = "route-model"
	expires := time.Now().Add(time.Hour).Unix()
	auto := fmt.Sprintf(`{"selected_model":{"id":"%s","supported_endpoints":["/chat/completions"]},"expires_at":%d,"session_token":"private-session","hydra_scores":%s}`, model, expires, scores)
	fusion := fmt.Sprintf(`{"fusion_mode":"hydrafusion-max","fusion_pattern":"critique","plan_version":"2","hydra_scores":%s,"session":{"token":"private-session","expires_at":%d},"steps":[{"role":"draft","model_id":"route-model"},{"role":"critic","model_id":"route-model"},{"role":"revision","model_id":"route-model"}]}`, scores, expires)
	high := strings.Replace(fusion, "hydrafusion-max", "hydrafusion", 1)
	var meta copilot.AutoMetadata
	if err := json.Unmarshal([]byte(`{"tiers":[{"id":"balance","enabled":true},{"id":"hydrafusion","enabled":true},{"id":"hydrafusion-max","enabled":true}]}`), &meta); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, logicalModel, response string
		statuses                     []int
		level                        log.Level
		want                         []string
	}{
		{"scored anchor", copilot.FusionStandardModel, auto, []int{200}, log.DebugLevel, []string{"intent=anchor", "hydra_scores=" + scores, "decision=use_candidate"}},
		{"keep anchor", copilot.FusionStandardModel, auto, []int{200}, log.DebugLevel, []string{"intent=drift_check", "decision=keep_anchor", `candidate_model="route-model"`, `effective_model="anchor-model"`, "anchor_cap_vector=" + scores, "hydra_scores=" + scores, "drift_distance=0", "escalate_threshold=2"}},
		{"invalid scores", copilot.FusionStandardModel, strings.Replace(auto, scores, "{}", 1), []int{200}, log.DebugLevel, []string{"scores_status=invalid"}},
		{"RL without scores", copilot.FusionStandardModel, strings.Replace(auto, `"hydra_scores":`+scores, `"hydra_rl_multi_turn":{"state_token":"private-state","skip_turns":2}`, 1), []int{200}, log.DebugLevel, []string{"scores_status=missing", "skip_turns=2"}},
		{"upstream plan after retry", copilot.FusionMaxModel, fusion, []int{503, 200}, log.DebugLevel, []string{"source=upstream", "pattern=critique", `steps="draft=route-model,critic=route-model,revision=route-model"`, "retry_reason=upstream_503", "hydra_scores=" + scores}},
		{"high scores", copilot.FusionHighModel, high, []int{200}, log.DebugLevel, []string{"source=upstream", "pattern=critique", "hydra_scores=" + scores}},
		{"high missing scores", copilot.FusionHighModel, strings.Replace(high, `"hydra_scores":`+scores+",", "", 1), []int{200}, log.DebugLevel, []string{"source=upstream", "scores_status=missing"}},
		{"max invalid scores", copilot.FusionMaxModel, strings.Replace(fusion, scores, "{}", 1), []int{200}, log.DebugLevel, []string{"source=upstream", "scores_status=invalid"}},
		{"catalog fallback", copilot.FusionHighModel, "{}", []int{200}, log.DebugLevel, []string{"source=catalog_fallback", "pattern=solo", `reason="invalid_plan"`, `steps="generation=route-model"`}},
		{"failed lookup", copilot.FusionStandardModel, "private-body", []int{429}, log.DebugLevel, []string{"Copilot plan lookup failed", "http_status=429", "result_status=429"}},
		{"debug disabled", copilot.FusionMaxModel, fusion, []int{200}, log.InfoLevel, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger.SetLevel(tc.level)
			auth := copilotTestAuth(t, t.Name(), model, copilot.Chat)
			auth.CopilotCatalog = auth.CopilotCatalog.WithAuto(meta)
			calls := 0
			priming := tc.name == "keep anchor"
			ctx, _ := copilotLoggingTestContext(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				body, status := tc.response, http.StatusOK
				if priming {
					body = strings.Replace(auto, model, "anchor-model", 1)
				} else {
					if calls == len(tc.statuses) {
						t.Fatal("unexpected routing request")
					}
					status = tc.statuses[calls]
					calls++
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
			}))
			ctx = logging.WithRequestID(ctx, requestID)
			e := NewCopilotExecutor(&config.Config{})
			opts := x.Options{SourceFormat: tr.FormatOpenAI, Headers: http.Header{"X-Session-Id": {"session"}}}
			req := x.Request{Model: tc.logicalModel, Payload: []byte(`{"messages":[{"role":"user","content":"private-prompt"}]}`)}
			if priming {
				first := x.Request{Model: tc.logicalModel, Payload: []byte(`{"messages":[{"role":"user","content":"first"}]}`)}
				if _, err := e.planRoute(ctx, auth, first, opts, false, func(copilotAttemptRoute) error { return nil }); err != nil {
					t.Fatal(err)
				}
				priming = false
			}
			hook.Reset()
			opts.Headers.Set("Idempotency-Key", "same-request")
			preview, err := e.PlanRequestRoute(ctx, auth, req, opts, false)
			if (err != nil) != (tc.name == "failed lookup") {
				t.Fatalf("unexpected lookup result: %v", err)
			}
			if err == nil {
				if _, errReuse := e.PlanRequestRoute(ctx, auth, req, preview, false); errReuse != nil {
					t.Fatal(errReuse)
				}
			}
			if calls != len(tc.statuses) {
				t.Fatalf("routing calls = %d, want %d", calls, len(tc.statuses))
			}
			var lines []string
			for _, entry := range hook.AllEntries() {
				if entry.Data["operation"] != "copilot_plan" {
					continue
				}
				if entry.Level != log.DebugLevel || entry.Data["request_id"] != requestID {
					t.Fatalf("unexpected level or request ID: %v", entry)
				}
				line, errFormat := (&logging.LogFormatter{}).Format(entry)
				if errFormat != nil {
					t.Fatal(errFormat)
				}
				lines = append(lines, string(line))
			}
			if tc.want == nil {
				if len(lines) != 0 {
					t.Fatalf("unexpected plan logs: %v", lines)
				}
				return
			}
			if len(lines) != 1 {
				t.Fatalf("expected one plan log, got %v", lines)
			}
			for _, want := range append(tc.want, "[abcd1234]", "elapsed_ms=", fmt.Sprintf("attempts=%d", calls)) {
				if !strings.Contains(lines[0], want) {
					t.Errorf("missing %q in %s", want, lines[0])
				}
			}
			for _, secret := range []string{"private-prompt", "private-session", "private-state", "private-body", "test-credential"} {
				if strings.Contains(lines[0], secret) {
					t.Fatal("plan log contained private request data")
				}
			}
		})
	}
}
