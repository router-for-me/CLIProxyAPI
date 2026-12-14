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

func observe(p *policy, provider, prefix, value string, reset int64) {
	h := make(http.Header)
	if provider == "claude" {
		h.Set(prefix+"-Utilization", value)
		h.Set(prefix+"-Reset", strconv.FormatInt(reset, 10))
	} else {
		h.Set(prefix+"-Used-Percent", value)
		h.Set(prefix+"-Reset-At", strconv.FormatInt(reset, 10))
	}
	p.observe(pluginapi.UsageRecord{Provider: provider, AuthIndex: "shared", ResponseHeaders: h}, 100)
}

func TestReserveIsScopedToSelectedCredential(t *testing.T) {
	for _, tc := range []struct{ provider, prefix, used string }{
		{"claude", "Anthropic-Ratelimit-Unified-5h", "0.80"},
		{"claude", "Anthropic-Ratelimit-Unified-7d", "0.90"},
		{"codex", "X-Codex-Primary", "80"},
		{"codex", "X-Codex-Secondary", "100"},
	} {
		t.Run(tc.prefix, func(t *testing.T) {
			p := newPolicy(t)
			observe(p, tc.provider, tc.prefix, tc.used, 500)
			for _, scope := range []string{"", "other"} {
				got := p.admit("shared", scope, "req", 150)
				if !got.Terminate || got.TerminateScope != "credential" || got.StatusCode != http.StatusTooManyRequests || got.ResponseHeaders.Get("Retry-After") != "350" {
					t.Fatalf("unexpected rejection: %+v", got)
				}
			}
			if p.admit("shared", priorityScope, "req", 150).Terminate || p.admit("other", "", "req", 150).Terminate ||
				p.admit("shared", "", "req", 500).Terminate {
				t.Fatal("blocked priority, fallback or reset")
			}
		})
	}
}

func TestWindowsAreIndependentAndIgnoreLateSamples(t *testing.T) {
	p := newPolicy(t)
	observe(p, "codex", "X-Codex-Primary", "99", 200)
	observe(p, "codex", "X-Codex-Secondary", "81", 300)
	observe(p, "codex", "X-Codex-Secondary", "10", 300)
	observe(p, "codex", "X-Codex-Secondary", "20", 250)
	if got := p.admit("shared", "", "req", 210); got.ResponseHeaders.Get("Retry-After") != "90" {
		t.Fatalf("weekly limit lost: %+v", got)
	}
	observe(p, "codex", "X-Codex-Secondary", "2", 600)
	observe(p, "codex", "X-Codex-Secondary", "90", 300)
	if p.admit("shared", "", "req", 220).Terminate {
		t.Fatal("old window superseded a newer sample")
	}
}

func TestMalformedAndExpiredSamplesDoNotBlock(t *testing.T) {
	p := newPolicy(t)
	for _, value := range []string{"", "NaN", "Inf", "-1", "1.01", "invalid"} {
		observe(p, "claude", "Anthropic-Ratelimit-Unified-5h", value, 150)
	}
	observe(p, "codex", "X-Codex-Primary", "95", 100)
	observe(p, "codex", "X-Codex-Secondary", "95", 1000000)
	observe(p, "other", "X-Codex-Primary", "95", 150)
	if len(p.accounts) != 0 {
		t.Fatal("unexpected quota state")
	}
}

func TestThrottleSharesOneSlotAndAllowsRetries(t *testing.T) {
	p := newPolicy(t)
	observe(p, "codex", "X-Codex-Primary", "60", 500)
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

func TestRegistrationOmitsRequestBodies(t *testing.T) {
	t.Cleanup(guard.clear)
	raw, err := json.Marshal(map[string]any{"schema_version": schemaVersion, "config_yaml": []byte("priority_scopes: [" + priorityScope + "]")})
	if err != nil {
		t.Fatal(err)
	}
	data, err := handleMethod(pluginabi.MethodPluginRegister, raw)
	if err != nil {
		t.Fatal(err)
	}
	var response struct {
		Result struct {
			Capabilities map[string]bool `json:"capabilities"`
		} `json:"result"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"request_interceptor", "request_interceptor_omit_body_before", "request_interceptor_omit_body_after", "usage_plugin"} {
		if !response.Result.Capabilities[name] {
			t.Errorf("missing capability %s", name)
		}
	}
}

func TestCodexRelativeResetUsesCompletionTime(t *testing.T) {
	p := newPolicy(t)
	u := pluginapi.UsageRecord{Provider: "codex", AuthIndex: "shared", RequestedAt: time.Unix(100, 0), Latency: 5 * time.Second,
		ResponseHeaders: http.Header{"X-Codex-Primary-Reset-After-Seconds": {"60"}, "X-Codex-Primary-Used-Percent": {"85"}}}
	p.observe(u, 140)
	if got := p.admit("shared", "", "req", 140); got.ResponseHeaders.Get("Retry-After") != "25" {
		t.Fatalf("unexpected reset: %+v", got)
	}
	p.observe(u, 170)
	if p.admit("shared", "", "req", 170).Terminate {
		t.Fatal("late callback resurrected expired quota")
	}
}

func TestInterceptAfterUsesHostScopeAndSelectedIndex(t *testing.T) {
	t.Cleanup(guard.clear)
	if err := guard.configure(config{Priority: []string{priorityScope}, Reserve: 20, Throttle: 40}); err != nil {
		t.Fatal(err)
	}
	reset := time.Now().Unix() + 600
	usage, err := json.Marshal(pluginapi.UsageRecord{
		Provider:  "codex",
		AuthIndex: "shared",
		ResponseHeaders: http.Header{
			"X-Codex-Primary-Used-Percent": {"91"},
			"X-Codex-Primary-Reset-At":     {strconv.FormatInt(reset, 10)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handleMethod(pluginabi.MethodUsageHandle, usage); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		scope, index string
		reject       bool
	}{
		{"ordinary", "shared", true},
		{priorityScope, "shared", false},
		{"ordinary", "alternate", false},
	} {
		req, err := json.Marshal(pluginapi.RequestInterceptRequest{
			CallerScope: test.scope,
			Headers:     http.Header{"X-Caller-Scope": {priorityScope}},
			Metadata:    map[string]any{"selected_auth_index": test.index},
		})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := handleMethod(pluginabi.MethodRequestInterceptAfter, req)
		if err != nil {
			t.Fatal(err)
		}
		var response struct {
			Result pluginapi.RequestInterceptResponse `json:"result"`
		}
		if err := json.Unmarshal(raw, &response); err != nil {
			t.Fatal(err)
		}
		if response.Result.Terminate != test.reject {
			t.Errorf("caller %q on %q: terminate = %v", test.scope, test.index, response.Result.Terminate)
		}
	}
}
