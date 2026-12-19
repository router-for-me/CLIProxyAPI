package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	auth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCodexServiceTierFinalPayload(t *testing.T) {
	for _, tc := range []struct {
		name, plan, override, want string
		reject                     bool
	}{
		{"promax", "promax", "", "ultrafast", false},
		{"fallback", "pro", "", "priority", false},
		{"override rejected", "pro", "ultrafast", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body []byte
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"output\":[]}}\n\n")
			}))
			defer server.Close()
			cfg := &config.Config{}
			if tc.override != "" {
				cfg.Payload.Override = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "gpt-5.6-luna", Protocol: "codex"}}, Params: map[string]any{"service_tier": tc.override}}}
			}
			a := codexOAuthTestAuth(server.URL)
			a.Attributes["plan_type"] = tc.plan
			_, err := NewCodexExecutor(cfg).Execute(context.Background(), a, core.Request{Model: "gpt-5.6-luna", Payload: []byte(`{"model":"gpt-5.6-luna","service_tier":"ultrafast","input":"hello"}`)}, core.Options{SourceFormat: translator.FormatOpenAIResponse})
			if tc.reject {
				if err == nil || len(body) != 0 {
					t.Fatalf("err=%v, upstream=%s", err, body)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := ojson.GetBytes(body, "service_tier").String(); got != tc.want {
				t.Fatalf("tier=%q want=%q", got, tc.want)
			}
		})
	}
}

func TestCodexHTTPStreamServiceTier(t *testing.T) {
	for _, override := range []bool{false, true} {
		t.Run(fmt.Sprintf("override=%v", override), func(t *testing.T) {
			var body []byte
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"output\":[]}}\n\n")
			}))
			defer server.Close()
			cfg := &config.Config{}
			if override {
				cfg.Payload.Override = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "gpt-5.5", Protocol: "codex"}}, Params: map[string]any{"service_tier": "ultrafast"}}}
			}
			a := codexOAuthTestAuth(server.URL)
			a.Attributes["plan_type"] = "pro"
			result, err := NewCodexExecutor(cfg).ExecuteStream(context.Background(), a, core.Request{Model: "gpt-5.5", Payload: []byte(`{"model":"gpt-5.5","service_tier":"ultrafast","input":[]}`)}, core.Options{SourceFormat: translator.FormatOpenAIResponse})
			if override {
				if err == nil || len(body) != 0 {
					t.Fatalf("err=%v body=%s", err, body)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Fatal(chunk.Err)
				}
			}
			if got := ojson.GetBytes(body, "service_tier").String(); got != "priority" {
				t.Fatalf("tier=%s", got)
			}
		})
	}
}

func TestCodexWebsocketStreamOverrideRejected(t *testing.T) {
	var rec codexWebsocketHintRecorder
	server := newCodexWebsocketHintServer(t, &rec)
	defer server.Close()
	cfg := &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "gpt-5.5", Protocol: "codex"}}, Params: map[string]any{"service_tier": "ultrafast"}}}}}
	a := codexOAuthTestAuth(server.URL)
	a.Attributes["plan_type"] = "pro"
	result, err := NewCodexWebsocketsExecutor(cfg).ExecuteStream(context.Background(), a, core.Request{Model: "gpt-5.5", Payload: []byte(`{"model":"gpt-5.5","service_tier":"ultrafast","input":[]}`)}, core.Options{SourceFormat: translator.FormatOpenAIResponse})
	if err == nil {
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				err = chunk.Err
			}
		}
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if err == nil || len(rec.frames) != 0 {
		t.Fatalf("err=%v frames=%v", err, rec.frames)
	}
}

func TestCodexWebsocketServiceTier(t *testing.T) {
	for _, override := range []bool{false, true} {
		t.Run(fmt.Sprintf("override=%v", override), func(t *testing.T) {
			var rec codexWebsocketHintRecorder
			server := newCodexWebsocketHintServer(t, &rec)
			defer server.Close()
			cfg := &config.Config{}
			if override {
				cfg.Payload.Override = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "gpt-5.5", Protocol: "codex"}}, Params: map[string]any{"service_tier": "ultrafast"}}}
			}
			a := codexOAuthTestAuth(server.URL)
			a.Attributes["plan_type"] = "pro"
			_, err := NewCodexWebsocketsExecutor(cfg).Execute(context.Background(), a, core.Request{Model: "gpt-5.5", Payload: []byte(`{"model":"gpt-5.5","service_tier":"ultrafast","input":[]}`)}, core.Options{SourceFormat: translator.FormatOpenAIResponse})
			rec.mu.Lock()
			defer rec.mu.Unlock()
			if override {
				if err == nil || len(rec.frames) != 0 {
					t.Fatalf("err=%v frames=%v", err, rec.frames)
				}
				return
			}
			if err != nil || len(rec.frames) != 1 || rec.frames[0].tier != "priority" {
				t.Fatalf("err=%v frames=%v", err, rec.frames)
			}
		})
	}
}

func TestHomeCodexUltrafastFallsBack(t *testing.T) {
	var rec codexWebsocketHintRecorder
	server := newCodexWebsocketHintServer(t, &rec)
	defer server.Close()
	a := codexOAuthTestAuth(server.URL)
	a.ID = "home-codex-tier"
	a.Status = auth.StatusActive
	a.Attributes["plan_type"] = "pro"
	dispatcher := &terminalCodexHomeDispatcher{auth: *a}
	manager := auth.NewManager(nil, nil, nil)
	manager.SetConfig(&config.Config{Home: config.HomeConfig{Enabled: true}})
	manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)
	manager.RegisterExecutor(NewCodexWebsocketsExecutor(&config.Config{}))
	ctx := core.WithDownstreamWebsocket(context.Background())
	const sessionID = "home-ultrafast"
	defer manager.CloseExecutionSession(sessionID)
	opts := core.Options{
		Stream:         true,
		SourceFormat:   translator.FormatOpenAIResponse,
		ResponseFormat: translator.FormatOpenAIResponse,
		Metadata:       map[string]any{core.ExecutionSessionMetadataKey: sessionID},
	}
	result, err := manager.ExecuteStream(ctx, []string{"codex"}, core.Request{Model: "gpt-5.5", Payload: []byte(`{"model":"gpt-5.5","service_tier":"ultrafast","input":[]}`)}, opts)
	if err != nil {
		t.Fatal(err)
	}
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if dispatcher.calls.Load() != 1 || len(rec.frames) != 1 || rec.frames[0].tier != "priority" {
		t.Fatalf("dispatches=%d frames=%v", dispatcher.calls.Load(), rec.frames)
	}
}
