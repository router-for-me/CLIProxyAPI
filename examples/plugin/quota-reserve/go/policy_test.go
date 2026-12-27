package main

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

var priorityScope = strings.Repeat("a", 64)

func newPolicy(t *testing.T) *policy {
	t.Helper()
	p := &policy{}
	if err := p.configure(config{Priority: []string{priorityScope}, Reserve: 20, Throttle: 40}); err != nil {
		t.Fatal(err)
	}
	return p
}

func sample(provider, prefix, value string, reset int64) pluginapi.UsageRecord {
	h := make(http.Header)
	if provider == "claude" {
		h.Set(prefix+"-Utilization", value)
		h.Set(prefix+"-Reset", strconv.FormatInt(reset, 10))
	} else {
		h.Set(prefix+"-Used-Percent", value)
		h.Set(prefix+"-Reset-At", strconv.FormatInt(reset, 10))
	}
	return pluginapi.UsageRecord{Provider: provider, AuthIndex: "shared", ResponseHeaders: h}
}

func TestWindowsAreIndependentAndIgnoreLateSamples(t *testing.T) {
	p := newPolicy(t)
	p.observe(sample("codex", "X-Codex-Primary", "99", 200), 100)
	p.observe(sample("codex", "X-Codex-Secondary", "81", 300), 100)
	p.observe(sample("codex", "X-Codex-Secondary", "10", 300), 100)
	p.observe(sample("codex", "X-Codex-Secondary", "20", 250), 100)
	if got := p.admit("shared", "", "req", 210); got.ResponseHeaders.Get("Retry-After") != "90" {
		t.Fatalf("weekly limit lost: %+v", got)
	}
	p.observe(sample("codex", "X-Codex-Secondary", "2", 600), 100)
	p.observe(sample("codex", "X-Codex-Secondary", "90", 300), 100)
	if p.admit("shared", "", "req", 220).Terminate {
		t.Fatal("old window superseded a newer sample")
	}
}

func TestMalformedAndExpiredSamplesDoNotBlock(t *testing.T) {
	p := newPolicy(t)
	for _, value := range []string{"", "NaN", "Inf", "-1", "1.01", "invalid"} {
		p.observe(sample("claude", "Anthropic-Ratelimit-Unified-5h", value, 150), 100)
	}
	p.observe(sample("codex", "X-Codex-Primary", "95", 100), 100)
	p.observe(sample("codex", "X-Codex-Secondary", "95", 1000000), 100)
	p.observe(sample("other", "X-Codex-Primary", "95", 150), 100)
	if len(p.accounts) != 0 {
		t.Fatal("unexpected quota state")
	}
}

func TestThrottleSharesOneSlotAndAllowsRetries(t *testing.T) {
	p := newPolicy(t)
	p.observe(sample("codex", "X-Codex-Primary", "60", 500), 100)
	var wg sync.WaitGroup
	var allowed atomic.Int32
	for i := range 32 {
		wg.Go(func() {
			id := strconv.Itoa(i)
			if !p.admit("shared", "ordinary", id, 110).Terminate {
				allowed.Add(1)
				if p.admit("shared", "ordinary", id, 111).Terminate {
					t.Error("charged a retry twice")
				}
			}
		})
	}
	wg.Wait()
	if allowed.Load() != 1 {
		t.Fatalf("admitted %d requests", allowed.Load())
	}
	if p.admit("shared", priorityScope, "priority", 111).Terminate {
		t.Fatal("priority caller throttled")
	}
	if got := p.admit("shared", "second", "other", 112); got.ResponseHeaders.Get("Retry-After") != "8" {
		t.Fatalf("unexpected throttle: %+v", got)
	}
	if p.admit("shared", "second", "other", 120).Terminate {
		t.Fatal("slot did not reopen")
	}
}

func TestReconfigureValidatesBeforeReplacingPolicy(t *testing.T) {
	p := newPolicy(t)
	for _, cfg := range []config{
		{Reserve: 20, Throttle: 40},
		{Priority: []string{"not-a-scope"}, Reserve: 20, Throttle: 40},
		{Priority: []string{priorityScope}, Reserve: -1, Throttle: 40},
		{Priority: []string{priorityScope}, Reserve: 30, Throttle: 20},
		{Priority: []string{priorityScope}, Reserve: 20, Throttle: 101},
	} {
		if err := p.configure(cfg); err == nil {
			t.Error("invalid configuration accepted")
		}
	}
	if p.cfg.Reserve != 20 {
		t.Fatal("failed reload replaced the active policy")
	}
}

func TestCodexRelativeReset(t *testing.T) {
	p := newPolicy(t)
	u := pluginapi.UsageRecord{
		Provider: "codex", AuthIndex: "shared", RequestedAt: time.Unix(100, 0),
		ResponseHeaders: http.Header{"X-Codex-Primary-Reset-After-Seconds": {"400"}},
	}
	report := func(used string, latency time.Duration) {
		u.Latency = latency
		u.ResponseHeaders.Set("X-Codex-Primary-Used-Percent", used)
		p.observe(u, 140)
	}
	report("50", 30*time.Second)
	report("90", time.Second)
	if got := p.admit("shared", "", "req", 150).ResponseHeaders.Get("Retry-After"); got != "351" {
		t.Fatalf("estimated reset: Retry-After = %q, want 351", got)
	}
	p.observe(sample("codex", "X-Codex-Primary", "50", 500), 140)
	report("10", 30*time.Second)
	if got := p.admit("shared", "", "req", 150).ResponseHeaders.Get("Retry-After"); got != "350" {
		t.Fatalf("absolute reset: Retry-After = %q, want 350", got)
	}
	p.observe(u, 540)
	if p.admit("shared", "", "req", 540).Terminate {
		t.Fatal("late callback resurrected expired quota")
	}
}

func TestCodexEstimatedWindowRollover(t *testing.T) {
	previous := pluginapi.UsageRecord{
		Provider: "codex", AuthIndex: "shared", RequestedAt: time.Unix(100, 0), Latency: 30 * time.Second,
		ResponseHeaders: http.Header{
			"X-Codex-Primary-Used-Percent":        {"90"},
			"X-Codex-Primary-Reset-After-Seconds": {"400"},
		},
	}
	for _, kind := range []string{"absolute", "relative"} {
		t.Run(kind, func(t *testing.T) {
			guard := newPolicy(t)
			guard.observe(previous, 130)
			if !guard.admit("shared", "", "before", 499).Terminate {
				t.Fatal("previous window did not reserve quota")
			}
			next := sample("codex", "X-Codex-Primary", "1", 18500)
			if kind == "relative" {
				next.RequestedAt = time.Unix(501, 0)
				next.Latency = time.Second
				next.ResponseHeaders.Del("X-Codex-Primary-Reset-At")
				next.ResponseHeaders.Set("X-Codex-Primary-Reset-After-Seconds", "17999")
			}
			guard.observe(next, 502)
			guard.observe(previous, 503)
			if guard.admit("shared", "", "after", 504).Terminate {
				t.Fatal("previous peak carried into the new window")
			}
		})
	}
}

func callPlugin(t *testing.T, p *policy, method string, input any, now int64) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	reply, err := p.handleMethod(method, raw, now)
	if err != nil {
		t.Fatal(err)
	}
	var env pluginabi.Envelope
	if err := json.Unmarshal(reply, &env); err != nil || !env.OK {
		t.Fatalf("%s: %s", method, reply)
	}
	return env.Result
}

func TestPluginAdmission(t *testing.T) {
	for _, tc := range []struct{ provider, prefix, used string }{
		{"claude", "Anthropic-Ratelimit-Unified-5h", "0.80"},
		{"claude", "Anthropic-Ratelimit-Unified-7d", "0.90"},
		{"codex", "X-Codex-Primary", "80"},
		{"codex", "X-Codex-Secondary", "100"},
	} {
		t.Run(tc.prefix, func(t *testing.T) {
			var p policy
			reg := callPlugin(t, &p, pluginabi.MethodPluginRegister, map[string]any{
				"schema_version": schemaVersion,
				"config_yaml":    []byte("priority_scopes: [" + priorityScope + "]"),
			}, 100)
			for _, name := range []string{"request_interceptor", "request_interceptor_omit_body_before", "request_interceptor_omit_body_after", "usage_plugin"} {
				if !ojson.GetBytes(reg, "capabilities."+name).Bool() {
					t.Errorf("missing capability %s", name)
				}
			}
			callPlugin(t, &p, pluginabi.MethodUsageHandle, sample(tc.provider, tc.prefix, tc.used, 500), 100)
			for _, check := range []struct {
				index, scope string
				now          int64
				reject       bool
			}{
				{"shared", "ordinary", 150, true},
				{"shared", "", 150, true},
				{"shared", priorityScope, 150, false},
				{"other", "ordinary", 150, false},
				{"shared", "ordinary", 500, false},
			} {
				raw := callPlugin(t, &p, pluginabi.MethodRequestInterceptAfter, pluginapi.RequestInterceptRequest{
					CallerScope: check.scope,
					Headers:     http.Header{"X-Caller-Scope": {priorityScope}},
					Metadata:    map[string]any{"selected_auth_index": check.index},
				}, check.now)
				var got pluginapi.RequestInterceptResponse
				if err := json.Unmarshal(raw, &got); err != nil {
					t.Fatal(err)
				}
				if got.Terminate != check.reject {
					t.Errorf("%+v: terminate = %v", check, got.Terminate)
				}
				if got.Terminate && (got.TerminateScope != "credential" || got.StatusCode != http.StatusTooManyRequests || got.ResponseHeaders.Get("Retry-After") != "350") {
					t.Errorf("unexpected rejection: %+v", got)
				}
			}
		})
	}
}

func TestPluginRepeatedRequestID(t *testing.T) {
	for _, tc := range []struct {
		format string
		stream bool
		reject bool
	}{
		{"codex", true, true},
		{"codex", false, false},
		{"claude", true, false},
	} {
		t.Run(tc.format+"/stream="+strconv.FormatBool(tc.stream), func(t *testing.T) {
			guard := newPolicy(t)
			usage := sample("codex", "X-Codex-Primary", "70", 500)
			if tc.format == "claude" {
				usage = sample("claude", "Anthropic-Ratelimit-Unified-5h", "0.70", 500)
			}
			guard.observe(usage, 100)
			req := pluginapi.RequestInterceptRequest{
				RequestID: "lifecycle", CallerScope: "ordinary", ToFormat: tc.format, Stream: tc.stream,
				Metadata: map[string]any{"selected_auth_index": "shared"},
			}
			for _, now := range []int64{110, 112, 120} {
				raw := callPlugin(t, guard, pluginabi.MethodRequestInterceptAfter, req, now)
				var got pluginapi.RequestInterceptResponse
				if err := json.Unmarshal(raw, &got); err != nil {
					t.Fatal(err)
				}
				if got.Terminate != (tc.reject && now == 112) {
					t.Fatalf("at %d: terminate = %v", now, got.Terminate)
				}
				if got.Terminate && (got.StatusCode != http.StatusTooManyRequests || got.TerminateScope != "credential" || got.ResponseHeaders.Get("Retry-After") != "8") {
					t.Fatalf("unexpected throttle: %+v", got)
				}
			}
		})
	}
}

func TestThrottleEndsAtReset(t *testing.T) {
	p := newPolicy(t)
	p.observe(sample("codex", "X-Codex-Primary", "65", 115), 100)
	p.admit("shared", "ordinary", "first", 110)
	if got := p.admit("shared", "ordinary", "second", 112).ResponseHeaders.Get("Retry-After"); got != "3" {
		t.Fatalf("Retry-After = %q, want 3", got)
	}
}
