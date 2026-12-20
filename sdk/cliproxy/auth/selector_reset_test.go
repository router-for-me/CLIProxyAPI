package auth

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func resetHeaders(used int, weekly time.Time) http.Header {
	return http.Header{
		"X-Codex-Primary-Used-Percent":        {fmt.Sprint(used)},
		"X-Codex-Primary-Reset-After-Seconds": {"600"},
		"X-Codex-Primary-Window-Minutes":      {"300"},
		"X-Codex-Secondary-Window-Minutes":    {"10080"},
		"X-Codex-Secondary-Reset-At":          {fmt.Sprint(weekly.Unix())},
	}
}

func TestResetProviderDecision(t *testing.T) {
	for _, tc := range []struct {
		allowed, reached string
		blocked          bool
	}{
		{"true", "false", false}, {"", "false", false}, {"true", "", false}, {"", "", true}, {"false", "", true}, {"true", "true", true}, {"false", "false", true},
	} {
		t.Run(tc.allowed+"-"+tc.reached, func(t *testing.T) {
			a := &Auth{ID: "a", Provider: "codex", Status: StatusActive}
			now := time.Now()
			h := resetHeaders(100, now.Add(time.Hour))
			h.Set("X-Codex-Allowed", tc.allowed)
			h.Set("X-Codex-Limit-Reached", tc.reached)
			a.Quota.ObserveResponseHeadersForProvider(a.Provider, h, now)
			s := &EarliestResetSelector{}
			_, err := s.Pick(t.Context(), "codex", "gpt", executor.Options{}, []*Auth{a})
			if (err != nil) != tc.blocked {
				t.Fatalf("blocked=%t, err=%v", tc.blocked, err)
			}
		})
	}
	now := time.Now()
	a := &Auth{}
	a.verifyReset("gpt", now)
	a.recordReset(resetSample{at: now.Add(time.Second), windows: []resetWindow{{policy: -1}}})
	a.recordReset(resetSample{at: now.Add(2 * time.Second), windows: []resetWindow{{policy: 1, probeStarted: now.Add(-time.Second)}}})
	if a.resets.choice("gpt", now.Add(3*time.Second)).blockedUntil.IsZero() {
		t.Error("older poll replaced a direct denial")
	}
}

func TestResetManagerSelection(t *testing.T) {
	for _, affinity := range []bool{false, true} {
		var s Selector = &EarliestResetSelector{}
		if affinity {
			wrapper := NewSessionAffinitySelector(s)
			defer wrapper.Stop()
			s = wrapper
		}
		m := NewManager(nil, s, nil)
		providers := []string{"codex", "claude"}
		for _, p := range providers {
			m.RegisterExecutor(schedulerTestExecutor{provider: p})
			if _, err := m.Register(t.Context(), &Auth{ID: p, Provider: p, Status: StatusActive}); err != nil {
				t.Fatal(err)
			}
		}
		pick := func(want string, opts executor.Options) {
			t.Helper()
			got, _, _, err := m.pickNextMixed(t.Context(), providers, "", opts, nil)
			if err != nil || got.ID != want {
				t.Fatalf("affinity=%v want %s, got %v (%v)", affinity, want, got, err)
			}
		}
		observe := func(provider string, h http.Header) {
			ctx := logging.WithResponseHeadersHolder(t.Context())
			logging.SetResponseHeaders(ctx, h)
			m.MarkResult(ctx, Result{AuthID: provider, Provider: provider, Success: true})
		}
		opts := executor.Options{}
		pick("claude", opts)
		pick("codex", opts)
		now := time.Now()
		observe("codex", resetHeaders(20, now.Add(24*time.Hour)))
		observe("claude", http.Header{"Anthropic-Ratelimit-Unified-7d-Reset": {now.Add(time.Hour).Format(time.RFC3339)}})
		pick("claude", opts)
		// A Fable-only rejection can report both shared windows as full but allowed.
		observe("claude", http.Header{
			"Anthropic-Ratelimit-Unified-Status":         {"rejected"},
			"Anthropic-Ratelimit-Unified-Overage-Status": {"rejected"},
			"Anthropic-Ratelimit-Unified-5h-Status":      {"allowed_warning"},
			"Anthropic-Ratelimit-Unified-5h-Utilization": {"1.0"},
			"Anthropic-Ratelimit-Unified-7d-Status":      {"allowed"},
			"Anthropic-Ratelimit-Unified-7d-Utilization": {"1.0"},
		})
		pick("claude", opts)
		current, _ := m.GetByID("claude")
		for _, w := range current.resets.Windows {
			if w.Left == nil || *w.Left != 0 {
				t.Fatal("allowance changed the reported remaining fraction")
			}
		}
		pick("codex", executor.Options{Metadata: map[string]any{executor.PinnedAuthMetadataKey: "codex"}})
		observe("claude", http.Header{"Anthropic-Ratelimit-Unified-5h-Status": {"rejected"}})
		pick("codex", opts)
		if _, _, err := m.pickNext(t.Context(), "claude", "", opts, nil); err == nil {
			t.Fatal("exhausted pin eligible")
		}
		if _, _, err := m.ResetQuota(t.Context(), "claude"); err != nil {
			t.Fatal(err)
		}
		if _, _, err := m.pickNext(t.Context(), "claude", "", opts, nil); err != nil {
			t.Fatal(err)
		}
	}
}

func TestResetExactAlias(t *testing.T) {
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	cfg := &config.Config{}
	cfg.Codex.ModelLevelCooling = true
	cfg.CodexKey = []config.CodexKey{{APIKey: "test", Models: []config.CodexModel{{Name: "one", Alias: "public"}, {Name: "two", Alias: "public(low)"}}}}
	m.SetConfig(cfg)
	m.RegisterExecutor(schedulerTestExecutor{provider: "codex"})
	a := &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive, Attributes: map[string]string{"api_key": "test"}}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: "public"}, {ID: "public(low)"}, {ID: "one"}, {ID: "two"}})
	defer reg.UnregisterClient(a.ID)
	if _, err := m.Register(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	ctx := logging.WithResponseHeadersHolder(t.Context())
	logging.SetResponseHeaders(ctx, resetHeaders(100, time.Now().Add(time.Hour)))
	m.MarkResult(ctx, Result{Provider: "codex", AuthID: a.ID, Model: "public(low)", Success: true})
	for _, model := range []string{"public", "public(low)"} {
		_, err := m.SelectAuth(t.Context(), "codex", model, executor.Options{})
		if (err != nil) != (model == "public(low)") {
			t.Fatalf("%s: %v", model, err)
		}
	}
	m.SetSelector(&RoundRobinSelector{})
	logging.SetResponseHeaders(ctx, resetHeaders(100, time.Now().Add(time.Hour)))
	m.MarkResult(ctx, Result{Provider: "codex", AuthID: a.ID, Model: "public", RouteModel: "public", Success: true})
	m.SetSelector(&EarliestResetSelector{})
	if current, _ := m.GetByID(a.ID); !m.ResetBlocked(current, "public(low)", time.Now()) {
		t.Fatal("passive response cleared an unrelated upstream model")
	}
	logging.SetResponseHeaders(ctx, resetHeaders(0, time.Now().Add(time.Hour)))
	m.MarkResult(ctx, Result{Provider: "codex", AuthID: a.ID, Model: "public(low)", Success: true})
	current, _ := m.GetByID(a.ID)
	if !m.ResetBlocked(current, "public", time.Now()) || m.ResetBlocked(current, "public(low)", time.Now()) {
		t.Error("API-key route lost its upstream scope after switching strategies")
	}
}

func TestResetDenialScope(t *testing.T) {
	now := time.Unix(1800000000, 0)
	a := &Auth{Provider: "codex"}
	send := func(sec int, h http.Header) {
		at := now.Add(time.Duration(sec) * time.Second)
		a.recordReset(resetSample{at: at, windows: nativeWindows("codex", collectQuotaSignals("codex", h), at), success: true})
	}
	send(0, http.Header{"X-Codex-Allowed": {"false"}, "X-Codex-Secondary-Reset-After-Seconds": {"60"}})
	send(5, http.Header{"X-Codex-Primary-Used-Percent": {"20"}, "X-Codex-Primary-Reset-After-Seconds": {"600"}})
	if until := a.resets.choice("gpt", now.Add(6*time.Second)).blockedUntil; !until.Equal(now.Add(time.Minute)) {
		t.Fatalf("healthy primary changed denial for unknown secondary: %v", until)
	}
	send(10, http.Header{"X-Codex-Secondary-Used-Percent": {"150"}})
	send(10, http.Header{"X-Codex-Secondary-Used-Percent": {"20"}})
	if a.resets.choice("gpt", now.Add(11*time.Second)).blockedUntil.After(now) {
		t.Fatal("newer receipt at equal timestamp did not recover")
	}
}

func TestResetCalendar(t *testing.T) {
	at := time.Unix(1800000000, 0)
	a := &Auth{Provider: "codex"}
	send := func(minute int, h http.Header) {
		t1 := at.Add(time.Duration(minute) * time.Minute)
		a.recordReset(resetSample{at: t1, windows: nativeWindows("codex", collectQuotaSignals("codex", h), t1)})
	}
	send(0, resetHeaders(100, at.Add(time.Hour)))
	send(6, http.Header{"X-Codex-Primary-Reset-After-Seconds": {"600"}})
	send(5, http.Header{"X-Codex-Primary-Reset-After-Seconds": {"30"}})
	if a.resets.choice("gpt", at.Add(7*time.Minute)).blockedUntil.After(at) {
		t.Fatal("old usage crossed corrected boundary")
	}
	send(8, http.Header{"X-Codex-Primary-Used-Percent": {"100"}})
	send(9, http.Header{"X-Codex-Allowed": {"true"}})
	if a.resets.choice("gpt", at.Add(9*time.Minute)).blockedUntil.After(at) {
		t.Fatal("explicit allowance ignored")
	}
	send(10, http.Header{"X-Codex-Allowed": {"false"}})
	if !a.resets.choice("gpt", at.Add(10*time.Minute)).blockedUntil.Equal(at.Add(16 * time.Minute)) {
		t.Fatal("denial did not use corrected calendar")
	}
	send(11, http.Header{"X-Codex-Primary-Reset-After-Seconds": {"60"}})
	if until := a.resets.choice("gpt", at.Add(11*time.Minute)).blockedUntil; !until.Equal(at.Add(12 * time.Minute)) {
		t.Errorf("wrong retry time after correction: %v", until)
	}
	if !a.resets.choice("gpt", at.Add(12*time.Minute)).blockedUntil.IsZero() {
		t.Fatal("partial calendar correction left the denial on its old deadline")
	}
}

type resetProbeExecutor struct {
	schedulerTestExecutor
	calls atomic.Int32
}

func (e *resetProbeExecutor) FetchResetHeaders(ctx context.Context, a *Auth) (http.Header, error) {
	if e.calls.Add(1) == 1 {
		<-ctx.Done()
	}
	return resetHeaders(100, time.Now().Add(time.Hour)), nil
}

func TestResetPollReceipt(t *testing.T) {
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	a, err := m.Register(t.Context(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
	if err != nil {
		t.Fatal(err)
	}
	e := &resetProbeExecutor{}
	e.calls.Store(1)
	started := time.Now().Add(-11 * time.Minute)
	m.mu.Lock()
	m.auths[a.ID].verifyReset("verified", time.Now().Add(-time.Minute))
	m.mu.Unlock()
	before := time.Now()
	m.fetchReset(t.Context(), a, e, nil, started)
	got, _ := m.GetByID(a.ID)
	if got.Quota.ObservedAt.Before(before) || got.resets == nil || !got.resets.Observed.Equal(got.Quota.ObservedAt) ||
		!got.resets.choice("gpt", time.Now()).blockedUntil.Equal(got.Quota.ObservedAt.Add(10*time.Minute)) {
		t.Error("poll backdated usage or its relative deadline")
	}
	if m.ResetBlocked(got, "verified", time.Now()) || !m.ResetBlocked(got, "gpt", time.Now()) {
		t.Error("poll launched before verification used the wrong model scope")
	}
	if _, _, err = m.ResetQuota(t.Context(), a.ID); err != nil {
		t.Fatal(err)
	}
	m.fetchReset(t.Context(), a, e, nil, started)
	got, _ = m.GetByID(a.ID)
	if m.ResetBlocked(got, "gpt", time.Now()) || !got.Quota.ObservedAt.IsZero() {
		t.Fatal("poll launched before a manual reset republished quota")
	}
	started = time.Now()
	m.mu.Lock()
	m.auths[a.ID].verifyReset("verified", time.Now())
	m.mu.Unlock()
	ctx := logging.WithResponseHeadersHolder(t.Context())
	logging.SetResponseHeaders(ctx, http.Header{"X-Codex-Primary-Used-Percent": {"100"}})
	m.MarkResult(ctx, Result{AuthID: a.ID, Provider: a.Provider, Model: "verified", Success: true})
	m.fetchReset(t.Context(), a, e, nil, started)
	got, _ = m.GetByID(a.ID)
	if !got.resets.choice("verified", time.Now()).blockedUntil.Equal(got.Quota.ObservedAt.Add(10 * time.Minute)) {
		t.Error("older poll lost the newer counter or its missing reset time")
	}
	now := time.Now()
	direct := &Auth{}
	direct.recordReset(resetSample{at: now, windows: []resetWindow{{Name: "Primary", Left: fraction(0), Reset: now.Add(time.Minute)}}})
	direct.recordReset(resetSample{at: now.Add(time.Second), windows: []resetWindow{{Name: "Primary", Left: fraction(1), probeStarted: now.Add(-time.Minute), Reset: now.Add(-time.Second)}}})
	if !direct.resets.choice("gpt", now.Add(time.Second)).blockedUntil.Equal(now.Add(time.Minute)) {
		t.Error("old poll replaced a newer direct deadline")
	}
	corrected := now.Add(20 * time.Minute)
	direct.recordReset(resetSample{at: now.Add(3 * time.Second), windows: []resetWindow{{Name: "Primary", Reset: corrected}}})
	direct.recordReset(resetSample{at: now.Add(4 * time.Second), windows: []resetWindow{{Name: "Primary", Left: fraction(0), probeStarted: now.Add(2 * time.Second), Reset: now.Add(10 * time.Minute)}}})
	if !direct.resets.choice("gpt", now.Add(5*time.Second)).blockedUntil.Equal(corrected) {
		t.Error("poll rewound a newer calendar correction")
	}
}

func TestResetPollSingleFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		m := NewManager(nil, &EarliestResetSelector{}, nil)
		e := &resetProbeExecutor{schedulerTestExecutor: schedulerTestExecutor{provider: "codex"}}
		m.RegisterExecutor(e)
		if _, err := m.Register(ctx, &Auth{ID: "a", Provider: "codex", Status: StatusActive}); err != nil {
			t.Fatal(err)
		}
		go m.pollResets(ctx)
		synctest.Wait()
		time.Sleep(31 * time.Minute)
		synctest.Wait()
		if e.calls.Load() != 1 {
			t.Fatalf("overlapping probes: %d", e.calls.Load())
		}
		cancel()
		synctest.Wait()
		a, _ := m.GetByID("a")
		if a.resets != nil {
			t.Fatal("cancelled probe published")
		}
	})
}

func TestResetPluginVerify(t *testing.T) {
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	a, err := m.Register(t.Context(), &Auth{ID: t.Name(), Provider: "zcode", Status: StatusActive})
	if err != nil {
		t.Fatal(err)
	}
	var pollStarted time.Time
	e := &issue7737VerifyExecutor{id: a.Provider}
	e.onStream = func(context.Context, *Auth, executor.Request, executor.Options) (*executor.StreamResult, error) {
		m.mu.Lock()
		now := time.Now()
		if pollStarted.IsZero() {
			pollStarted = now
		}
		m.auths[a.ID].recordReset(resetSample{at: now, windows: []resetWindow{{plugin: true, Left: fraction(0), probeStarted: pollStarted}}})
		m.mu.Unlock()
		ch := make(chan executor.StreamChunk, 1)
		ch <- executor.StreamChunk{Payload: []byte(`data: {"type":"response.completed","response":{"status":"completed"}}` + "\n\n")}
		close(ch)
		return &executor.StreamResult{Chunks: ch}, nil
	}
	m.RegisterExecutor(e)
	current, err := m.VerifyInference(t.Context(), a.ID, "glm")
	if err == nil || !m.ResetBlocked(current, "glm", time.Now()) {
		t.Fatalf("verification cleared a more recent plugin denial: %v", err)
	}
	pollStarted = time.Now().Add(-time.Second)
	current, err = m.VerifyInference(t.Context(), a.ID, "glm")
	if err != nil || m.ResetBlocked(current, "glm", time.Now()) || !m.ResetBlocked(current, "other", time.Now()) {
		t.Fatalf("older poll overrode verification or lost its sibling denial: %v", err)
	}
	m.SetSelector(&RoundRobinSelector{})
	current, err = m.VerifyInference(t.Context(), a.ID, "other")
	m.SetSelector(&EarliestResetSelector{})
	if err != nil || m.ResetBlocked(current, "other", time.Now()) {
		t.Fatalf("switching back lost a successful verification: %v", err)
	}
}

func TestResetPluginWindows(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	windows := pluginWindows(pluginapi.QuotaFetchResponse{ServerTimeOffsetMs: 60000, Groups: []pluginapi.QuotaGroup{{Buckets: []pluginapi.QuotaBucket{
		{Window: "gift", RemainingFraction: 0, ResetTime: now.Add(time.Hour).Format(time.RFC3339)},
		{Window: "5h", RemainingFraction: 0.1, ResetTime: now.Add(time.Minute * 10).Format(time.RFC3339)},
		{Window: "weekly", RemainingFraction: 0.2, ResetTime: now.Add(time.Hour + time.Minute).Format(time.RFC3339)},
	}}}})
	a := &Auth{}
	a.recordReset(resetSample{at: now, windows: windows})
	got := a.resets.choice("", now)
	if !got.deadline.Equal(now.Add(time.Hour)) || !got.blockedUntil.IsZero() {
		t.Fatalf("plugin decision %+v", got)
	}
	snapshot := func(at time.Time, buckets ...pluginapi.QuotaBucket) {
		a.recordReset(resetSample{at: at, windows: pluginWindows(pluginapi.QuotaFetchResponse{Groups: []pluginapi.QuotaGroup{{Buckets: buckets}}})})
	}
	weekly := pluginapi.QuotaBucket{Window: "weekly", RemainingFraction: 0.2, ResetTime: now.Add(time.Hour).Format(time.RFC3339)}
	snapshot(now.Add(time.Second), pluginapi.QuotaBucket{Window: "5h"}, weekly)
	if spark := a.resets.choice("muse-spark-1.3", now.Add(time.Second)); spark.blockedUntil.IsZero() || !spark.weekly {
		t.Errorf("Spark-named plugin route lost its account quota: %+v", spark)
	}
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	a.ID, a.Provider, a.Status = "plugin", "claude", StatusActive
	m.auths[a.ID] = a
	cfg := &config.Config{}
	cfg.Claude.ModelLevelCooling = true
	m.SetConfig(cfg)
	if m.resetChoice(a, "model", now.Add(time.Second)).blockedUntil.IsZero() {
		t.Error("cooling scope change discarded plugin quota")
	}
	m.SetSelector(&RoundRobinSelector{})
	ctx := logging.WithResponseHeadersHolder(t.Context())
	logging.SetResponseHeaders(ctx, http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"0.2"}})
	m.MarkResult(ctx, Result{AuthID: a.ID, Provider: a.Provider, Model: "model", Success: true})
	m.SetSelector(&EarliestResetSelector{})
	if !m.ResetBlocked(a, "model", time.Now()) {
		t.Error("passive native update discarded plugin quota")
	}
	snapshot(now.Add(time.Minute), weekly, pluginapi.QuotaBucket{Window: "5h", RemainingFraction: 0.5})
	if len(a.resets.Windows) != 3 || !a.resets.choice("", now.Add(time.Minute)).blockedUntil.IsZero() {
		t.Fatal("reordered snapshot retained an exhausted plugin window")
	}
}

func TestResetScopeAndLifecycle(t *testing.T) {
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	a, err := m.Register(t.Context(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive, Metadata: map[string]any{"account_id": "first"}})
	if err != nil {
		t.Fatal(err)
	}
	observe := func(ctx context.Context) {
		m.MarkResult(ctx, Result{AuthID: a.ID, Provider: "codex", Model: "gpt", Success: true, CredentialVersion: a.CredentialVersion})
	}
	snapshot := func() *Auth { v, _ := m.GetByID(a.ID); return v }
	ctx := m.captureReset(logging.WithResponseHeadersHolder(t.Context()), a, "gpt")
	logging.SetResponseHeaders(ctx, resetHeaders(100, time.Now().Add(time.Hour)))
	logging.MergeResponseHeaders(ctx, http.Header{"X-Codex-Bengalfox-Primary-Used-Percent": {"10"}})
	observe(ctx)
	current := snapshot()
	if !m.ResetBlocked(current, "gpt", time.Now()) || m.ResetBlocked(current, "gpt-spark", time.Now()) {
		t.Fatal("independent pools were conflated")
	}
	before := m.captureReset(logging.WithResponseHeadersHolder(t.Context()), a, "gpt")
	logging.SetResponseHeaders(before, resetHeaders(100, time.Now().Add(time.Hour)))
	if _, _, err = m.ResetQuota(t.Context(), a.ID); err != nil {
		t.Fatal(err)
	}
	observe(before)
	if m.ResetBlocked(snapshot(), "gpt", time.Now()) {
		t.Fatal("late stream revived reset quota")
	}
	if !m.ResetBlocked(current, "gpt", time.Now()) {
		t.Fatal("prior snapshot mutated")
	}
	h := m.captureReset(logging.WithResponseHeadersHolder(t.Context()), a, "gpt")
	logging.SetResponseHeaders(h, resetHeaders(100, time.Now().Add(time.Hour)))
	observe(m.newUpstreamAttemptContext(h))
	if m.ResetBlocked(snapshot(), "gpt", time.Now()) {
		t.Fatal("retry inherited failed attempt headers")
	}
	observe(h)
	rotated := snapshot()
	rotated.Metadata["access_token"] = "rotated"
	if _, err = m.Update(t.Context(), rotated); err != nil {
		t.Fatal(err)
	}
	if !m.ResetBlocked(snapshot(), "gpt", time.Now()) {
		t.Fatal("renewal lost quota")
	}
	replacement := snapshot()
	a = replacement.Clone() // In-flight request started after renewal, before the owner changed.
	replacement.Metadata["account_id"] = "other"
	if _, err = m.Update(t.Context(), replacement); err != nil {
		t.Fatal(err)
	}
	late := logging.WithResponseHeadersHolder(t.Context())
	logging.SetResponseHeaders(late, resetHeaders(100, time.Now().Add(time.Hour)))
	observe(late)
	if m.ResetBlocked(snapshot(), "gpt", time.Now()) {
		t.Fatal("replacement inherited old owner's quota")
	}
}

func TestResetStrategySwitch(t *testing.T) {
	for _, provider := range []string{"codex", "claude"} {
		for _, scoped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/scoped=%t", provider, scoped), func(t *testing.T) {
				m := NewManager(nil, &RoundRobinSelector{}, nil)
				cfg := &config.Config{}
				cfg.Codex.ModelLevelCooling, cfg.Claude.ModelLevelCooling = scoped, scoped
				m.SetConfig(cfg)
				m.SetOAuthModelAlias(map[string][]config.OAuthModelAlias{
					provider: {{Name: "target", Alias: "one"}, {Name: "two", Alias: "target"}},
				})
				if _, err := m.Register(t.Context(), &Auth{ID: provider, Provider: provider, Status: StatusActive}); err != nil {
					t.Fatal(err)
				}
				report := func(route, model string, used int) {
					ctx := logging.WithResponseHeadersHolder(t.Context())
					h := resetHeaders(used, time.Now().Add(time.Hour))
					if provider == "claude" {
						h = http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {fmt.Sprint(used / 100)}}
					} else if route == "one" {
						h.Set("X-Codex-Bengalfox-Primary-Used-Percent", fmt.Sprint(used))
					}
					logging.SetResponseHeaders(ctx, h)
					m.MarkResult(ctx, Result{AuthID: provider, Provider: provider, RouteModel: route, Model: model, Success: true})
				}
				blocked := func(model string) bool {
					a, _ := m.GetByID(provider)
					return m.ResetBlocked(a, model, time.Now())
				}
				report("one", "target", 100)
				if scoped && provider == "codex" {
					report("other", "other", 0) // The account's latest snapshot no longer mentions Spark.
				}
				if !scoped {
					m.MarkResult(t.Context(), Result{AuthID: provider, Provider: provider, Model: "verified", Success: true, CompletedResponse: true, OperatorVerify: true})
				}
				m.SetSelector(&EarliestResetSelector{})
				if !scoped && blocked("verified") {
					t.Error("initial activation lost a successful verification")
				}
				if scoped {
					m.MarkResult(t.Context(), Result{AuthID: provider, Provider: provider, Model: "two", Success: true, CompletedResponse: true, OperatorVerify: true})
				}
				wantBothBlocked := !scoped
				if !blocked("one") || blocked("two") != wantBothBlocked {
					t.Error("wrong quota scope after enabling")
				}
				if provider == "codex" && !blocked("gpt-spark") {
					t.Error("missed shared Spark quota before its first request")
				}
				report("two", "two", 0)
				if provider == "codex" && !blocked("gpt-spark") {
					t.Error("unrelated response cleared shared Spark quota")
				}
				if blocked("one") != scoped || blocked("two") {
					t.Error("another model's response lost the bootstrapped quota")
				}
				report("one", "target", 100)
				cfg.Codex.ModelLevelCooling, cfg.Claude.ModelLevelCooling = !scoped, !scoped
				m.SetConfig(cfg)
				if !blocked("one") || blocked("two") != scoped || blocked("") != scoped {
					t.Error("cooling scope change kept stale quota windows")
				}
				m.SetSelector(&RoundRobinSelector{})
				report("one", "target", 0)
				m.SetSelector(&EarliestResetSelector{})
				if blocked("one") || blocked("two") || provider == "codex" && blocked("gpt-spark") {
					t.Error("stale denial after re-enabling")
				}
			})
		}
	}
}

func TestResetPartialReload(t *testing.T) {
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	a, err := m.Register(t.Context(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive, Metadata: map[string]any{"account_id": "first"}})
	if err != nil {
		t.Fatal(err)
	}
	report := func(h http.Header) {
		ctx := logging.WithResponseHeadersHolder(t.Context())
		logging.SetResponseHeaders(ctx, h)
		m.MarkResult(ctx, Result{AuthID: a.ID, Provider: a.Provider, Model: "a", Success: true})
	}
	report(resetHeaders(100, time.Now().Add(time.Hour)))
	m.SetSelector(&RoundRobinSelector{})
	report(http.Header{"X-Codex-Bengalfox-Primary-Used-Percent": {"10"}})
	m.SetSelector(&EarliestResetSelector{})
	if current, _ := m.GetByID(a.ID); !m.ResetBlocked(current, "a", time.Now()) {
		t.Error("passive Spark update dropped the main quota")
	}
	cfg := &config.Config{}
	for _, scoped := range []bool{true, false, true} {
		cfg.Codex.ModelLevelCooling = scoped
		m.SetConfig(cfg)
	}
	current, _ := m.GetByID(a.ID)
	if len(current.resets.history) != 2 {
		t.Error("scope changes duplicated observations")
	}
	if !m.ResetBlocked(current, "a", time.Now()) || m.ResetBlocked(current, "b", time.Now()) {
		t.Error("partial Spark update lost or widened the main quota on reload")
	}
}

func TestResetPassiveReplacement(t *testing.T) {
	m := NewManager(nil, &RoundRobinSelector{}, nil)
	a, err := m.Register(t.Context(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive, Metadata: map[string]any{"account_id": "first"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := logging.WithResponseHeadersHolder(t.Context())
	logging.SetResponseHeaders(ctx, resetHeaders(100, time.Now().Add(time.Hour)))
	m.MarkResult(ctx, Result{AuthID: a.ID, Provider: a.Provider, Model: "gpt", Success: true})
	current, _ := m.GetByID(a.ID)
	current.Metadata["account_id"] = "second"
	if _, err = m.Update(t.Context(), current); err != nil {
		t.Fatal(err)
	}
	m.SetSelector(&EarliestResetSelector{})
	current, _ = m.GetByID(a.ID)
	if m.ResetBlocked(current, "gpt", time.Now()) {
		t.Error("passive quota leaked across owners")
	}
}

func TestResetPassiveReceipt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		a, err := m.Register(t.Context(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
		if err != nil {
			t.Fatal(err)
		}
		ctx := m.captureReset(logging.WithResponseHeadersHolder(t.Context()), a, "gpt")
		at := time.Now()
		logging.SetResponseHeaders(ctx, resetHeaders(100, at.Add(time.Hour)))
		credits := m.captureReset(logging.WithResponseHeadersHolder(t.Context()), a, "gpt")
		logging.SetResponseHeaders(credits, resetHeaders(100, at.Add(time.Hour)))
		time.Sleep(11 * time.Minute)
		logging.MergeResponseHeaders(credits, http.Header{"X-Codex-Credits-Balance": {"20"}})
		m.MarkResult(credits, Result{AuthID: a.ID, Provider: a.Provider, Model: "gpt", Success: true})
		passive, _ := m.GetByID(a.ID)
		if !m.resetChoice(passive, "gpt", time.Now()).blockedUntil.IsZero() {
			t.Error("credits shifted the original deadline")
		}
		logging.MergeResponseHeaders(ctx, http.Header{
			"X-Codex-Bengalfox-Primary-Used-Percent":        {"100"},
			"X-Codex-Bengalfox-Primary-Reset-After-Seconds": {"600"},
		})
		time.Sleep(time.Minute)
		m.MarkResult(ctx, Result{AuthID: a.ID, Provider: a.Provider, Model: "gpt", Success: true})
		m.SetSelector(&EarliestResetSelector{})
		current, _ := m.GetByID(a.ID)
		if !m.resetChoice(current, "gpt-spark", time.Now()).blockedUntil.Equal(at.Add(21 * time.Minute)) {
			t.Error("new Spark deadline anchored to the original response")
		}
		if choice := m.resetChoice(current, "gpt", time.Now()); !choice.blockedUntil.IsZero() || !choice.weekly {
			t.Fatalf("stream completion shifted a relative deadline: %+v", choice)
		}
		time.Sleep(34 * time.Minute)
		if m.resetChoice(current, "gpt", time.Now()).weekly {
			t.Error("a Spark event extended the main quota freshness")
		}
	})
}

func TestResetPassiveRollover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		a, err := m.Register(t.Context(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
		if err != nil {
			t.Fatal(err)
		}
		ctx := m.captureReset(logging.WithResponseHeadersHolder(t.Context()), a, "gpt")
		h := resetHeaders(100, time.Now().Add(time.Hour))
		h.Set("X-Codex-Allowed", "false")
		logging.SetResponseHeaders(ctx, h)
		time.Sleep(11 * time.Minute)
		logging.MergeResponseHeaders(ctx, resetHeaders(20, time.Now().Add(time.Hour)))
		m.MarkResult(ctx, Result{AuthID: a.ID, Provider: a.Provider, Model: "gpt", Error: &Error{HTTPStatus: 500, Message: "failed"}})
		m.SetSelector(&EarliestResetSelector{})
		current, _ := m.GetByID(a.ID)
		if m.ResetBlocked(current, "gpt", time.Now()) {
			t.Error("a later reset extended the previous denial")
		}
	})
}

func TestResetSharedPoolRecovery(t *testing.T) {
	m := NewManager(nil, &RoundRobinSelector{}, nil)
	cfg := &config.Config{}
	cfg.Codex.ModelLevelCooling = true
	m.SetConfig(cfg)
	for _, success := range []bool{false, true} {
		a := &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive}
		at := time.Now().Add(-time.Minute)
		report := func(model string, h http.Header, ok bool) {
			at = at.Add(time.Second)
			r := Result{AuthID: a.ID, Provider: a.Provider, Model: model, Success: ok}
			if !ok {
				r.Error = &Error{HTTPStatus: 500, Message: "failed"}
			}
			applyCredentialResult(t.Context(), a, r, model, at, h, CredentialResultPolicy{}, false, m.currentExecutionSeq)
		}
		report("a", http.Header{"X-Codex-Bengalfox-Allowed": {"false"}}, true)
		report("b", http.Header{"X-Codex-Bengalfox-Primary-Used-Percent": {"10"}}, success)
		report("b", nil, !success) // Later feedback without quota must not change the evidence.
		check := func() {
			t.Helper()
			if m.resetChoice(a, "gpt-spark", time.Now()).blockedUntil.IsZero() != success {
				t.Errorf("wrong Spark recovery (quota response success=%v)", success)
			}
		}
		check()
		m.recordReset(a, resetSample{at: time.Now(), windows: []resetWindow{{Name: "Primary", Model: "c", Left: fraction(1)}}})
		check()
	}
}

func TestResetBootstrapBoundary(t *testing.T) {
	for _, tc := range []struct{ reset, success bool }{{false, false}, {true, false}, {true, true}} {
		reset := tc.reset
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		a, err := m.Register(t.Context(), &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive})
		if err != nil {
			t.Fatal(err)
		}
		ctx := logging.WithResponseHeadersHolder(t.Context())
		logging.SetResponseHeaders(ctx, resetHeaders(100, time.Now().Add(time.Hour)))
		result := Result{AuthID: a.ID, Provider: a.Provider, Model: "gpt", Success: tc.success}
		if !tc.success {
			result.Error = &Error{HTTPStatus: 429, Message: "quota exhausted"}
		}
		m.MarkResult(ctx, result)
		if reset {
			if _, _, err := m.ResetQuota(t.Context(), a.ID); err != nil {
				t.Fatal(err)
			}
		}
		m.SetSelector(&EarliestResetSelector{})
		current, _ := m.GetByID(a.ID)
		if reset && m.ResetBlocked(current, "gpt", time.Now()) {
			t.Error("quota predating manual reset was reused")
		}
		logging.SetResponseHeaders(ctx, http.Header{"X-Codex-Primary-Used-Percent": {"10"}})
		m.MarkResult(ctx, Result{AuthID: a.ID, Provider: a.Provider, Model: "gpt", Success: true})
		current, _ = m.GetByID(a.ID)
		if m.resetChoice(current, "gpt", time.Now()).weekly == reset {
			t.Errorf("wrong weekly deadline after partial update (reset=%t)", reset)
		}
	}
}

func TestResetPriorityAndAffinity(t *testing.T) {
	now := time.Now()
	a := &Auth{ID: "a", Provider: "codex", Status: StatusActive, Attributes: map[string]string{"priority": "10"}}
	b := &Auth{ID: "b", Provider: "codex", Status: StatusActive}
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	set := func(a *Auth, pct int, d time.Duration) {
		a.Quota.ObserveResponseHeadersForProvider("codex", resetHeaders(pct, now.Add(d)), now)
	}
	set(a, 25, 24*time.Hour)
	set(b, 20, time.Hour)
	opts := executor.Options{OriginalRequest: []byte(`{"metadata":{"user_id":"user_x_account__session_ac980658-63bd-4fb3-97ba-8da64cb1e344"}}`)}
	s := NewSessionAffinitySelector(&EarliestResetSelector{})
	defer s.Stop()
	pick := func(id string) {
		t.Helper()
		_, available, err := m.availableAuthsForSelector(t.Context(), s, []*Auth{a, b}, "codex", "", now, false)
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.Pick(t.Context(), "codex", "", opts, available)
		if err != nil || got.ID != id {
			t.Fatalf("want %s, got %v (%v)", id, got, err)
		}
	}
	pick("a")
	delete(a.Attributes, "priority")
	pick("a")
	set(a, 100, 24*time.Hour)
	pick("b")
}

func TestResetWindowExpiry(t *testing.T) {
	now := time.Unix(1800000000, 0)
	a := &Auth{Provider: "codex"}
	a.recordReset(resetSample{at: now, windows: []resetWindow{{Name: "Primary", Left: fraction(0)}}})
	a.recordReset(resetSample{at: now.Add(40 * time.Minute), windows: []resetWindow{{Name: "Primary", Reset: now.Add(time.Hour)}}})
	if a.resets.choice("gpt", now.Add(46*time.Minute)).blockedUntil.After(now) {
		t.Fatal("metadata refreshed usage")
	}
	a.recordReset(resetSample{at: now.Add(47 * time.Minute), windows: []resetWindow{{Name: "Primary", Left: fraction(0)}}})
	a.verifyReset("gpt", now.Add(48*time.Minute))
	if !a.resets.choice("gpt", now.Add(49*time.Minute)).blockedUntil.IsZero() || a.resets.choice("other", now.Add(49*time.Minute)).blockedUntil.IsZero() {
		t.Fatal("verification crossed model scope")
	}
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	a = &Auth{Provider: "codex"}
	reset := now.Add(50 * time.Minute)
	a.recordReset(resetSample{at: now, model: "gpt", windows: []resetWindow{{Name: "Primary", Reset: reset}}})
	a.recordReset(resetSample{at: now.Add(44 * time.Minute), model: "gpt", windows: []resetWindow{{Name: "Primary", Left: fraction(0)}}})
	at := now.Add(46 * time.Minute)
	if !m.rebuildResets(a, at).choice("gpt", at).blockedUntil.Equal(reset) {
		t.Error("rebuild lost the deadline for a fresh counter")
	}
}

func TestResetPollInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		m := NewManager(nil, &RoundRobinSelector{}, nil)
		e := &resetProbeExecutor{schedulerTestExecutor: schedulerTestExecutor{provider: "codex"}}
		e.calls.Store(1)
		m.RegisterExecutor(e)
		if _, err := m.Register(ctx, &Auth{ID: "a", Provider: "codex", Status: StatusActive}); err != nil {
			t.Fatal(err)
		}
		go m.pollResets(ctx)
		synctest.Wait()
		if e.calls.Load() != 1 {
			t.Fatal("inactive strategy polled")
		}
		m.SetSelector(&EarliestResetSelector{})
		time.Sleep(time.Minute)
		synctest.Wait()
		a, _ := m.GetByID("a")
		if !m.ResetBlocked(a, "gpt", time.Now()) {
			t.Fatal("poll did not publish")
		}
		time.Sleep(14 * time.Minute)
		synctest.Wait()
		if e.calls.Load() != 2 {
			t.Fatal("polled early")
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if e.calls.Load() != 3 {
			t.Fatal("missed next poll")
		}
	})
}

func TestResetCheckpoint(t *testing.T) {
	now := time.Now().Add(-11 * time.Minute)
	a := &Auth{}
	a.recordReset(resetSample{at: now, windows: []resetWindow{{Name: "weekly", Period: weekSeconds, Reset: now.Add(time.Hour)}}})
	a.recordReset(resetSample{at: now, model: "quiet", windows: []resetWindow{{Name: "Primary", Model: "quiet", Left: fraction(0), Reset: now.Add(time.Hour)}}})
	for i := 1; i <= 600; i++ {
		a.recordReset(resetSample{at: now.Add(time.Duration(i) * time.Second), windows: []resetWindow{{Name: "weekly", Left: fraction(0.5)}}})
	}
	a.recordReset(resetSample{at: now.Add(8 * time.Minute), windows: []resetWindow{{Name: "weekly", Left: fraction(0)}}})
	got := a.resets.choice("", now.Add(11*time.Minute))
	if len(a.resets.history) > 512 || !got.weekly || !got.deadline.Equal(now.Add(time.Hour)) || !got.blockedUntil.IsZero() {
		t.Fatalf("replayed decision %+v", got)
	}
	a.recordReset(resetSample{at: now, windows: []resetWindow{{Name: "weekly", Model: "late", Left: fraction(0), Reset: now.Add(time.Hour)}}})
	if a.resets.choice("late", time.Now()).blockedUntil.IsZero() || !a.resets.choice("", time.Now()).blockedUntil.IsZero() {
		t.Error("checkpoint lost independent late usage or changed another scope")
	}
	a.recordReset(resetSample{at: now, windows: []resetWindow{{Name: "Primary", Left: fraction(0), Reset: now.Add(time.Hour)}}})
	if a.resets.choice("", time.Now()).blockedUntil.IsZero() {
		t.Error("a weekly checkpoint suppressed an independent primary window")
	}
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	a.Provider = "codex"
	state := &ModelState{}
	state.Quota.ObserveResponseHeadersForProvider("codex", http.Header{"X-Codex-Primary-Used-Percent": {"100"}}, now)
	a.ModelStates = map[string]*ModelState{"other": state}
	m.auths["busy"] = a
	cfg := &config.Config{}
	cfg.Codex.ModelLevelCooling = true
	m.SetConfig(cfg)
	if !m.ResetBlocked(a, "other", time.Now()) {
		t.Error("history compaction hid a fresh passive observation")
	}
	if !m.ResetBlocked(a, "quiet", time.Now()) {
		t.Error("scope rebuild discarded a compacted model quota")
	}
}

func TestResetPartialCompaction(t *testing.T) {
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	a := &Auth{ID: t.Name(), Provider: "codex", Status: StatusActive}
	m.auths[a.ID] = a
	now := time.Now().Add(-11 * time.Minute)
	report := func(at time.Time, model string, w resetWindow) {
		a.recordReset(resetSample{at: at, model: model, success: true, windows: []resetWindow{w}})
	}
	report(now, "a", resetWindow{Name: "Secondary", Left: fraction(0), Reset: now.Add(15 * time.Minute)})
	report(now.Add(time.Second), "b", resetWindow{Name: "Primary", Reset: now.Add(30 * time.Minute)})
	report(now.Add(2*time.Second), "c", resetWindow{Name: "Secondary", Left: fraction(0.9), Reset: now.Add(15 * time.Minute)})
	for i := 3; i <= 602; i++ {
		report(now.Add(time.Duration(i)*time.Second), "a", resetWindow{Name: "Primary", Pool: "spark", Left: fraction(0.5)})
	}
	report(now, "b", resetWindow{Name: "Primary", Left: fraction(0), Reset: now.Add(20 * time.Minute)})
	if !a.resets.choice("b", time.Now()).blockedUntil.Equal(now.Add(30 * time.Minute)) {
		t.Error("late counter did not use the newer calendar")
	}
	cfg := &config.Config{}
	cfg.Codex.ModelLevelCooling = true
	m.SetConfig(cfg)
	if !m.ResetBlocked(a, "a", time.Now()) || !m.ResetBlocked(a, "b", time.Now()) || m.ResetBlocked(a, "c", time.Now()) {
		t.Error("reloading after compaction lost the source model")
	}
}

func TestResetCompactedRecovery(t *testing.T) {
	a := &Auth{}
	at := time.Now().Add(-11 * time.Minute)
	a.recordReset(resetSample{at: at, model: "a", windows: []resetWindow{{Name: "Primary", Reset: at.Add(time.Hour)}, {policy: -1}}})
	a.recordReset(resetSample{at: at.Add(time.Second), model: "b", success: true, windows: []resetWindow{{Name: "Primary", Left: fraction(1)}}})
	a.recordReset(resetSample{at: at.Add(2 * time.Second), model: "b", windows: []resetWindow{{Name: "Primary", Left: fraction(0.5)}}})
	a.recordReset(resetSample{at: at.Add(3 * time.Second), windows: []resetWindow{{Model: "expired", Name: "Primary", Left: fraction(0), Reset: at.Add(time.Hour)}, {Model: "expired", Name: "Secondary", Reset: at.Add(time.Hour)}}})
	a.recordReset(resetSample{at: at.Add(4 * time.Second), windows: []resetWindow{{Model: "expired", Name: "Primary", Reset: at.Add(2 * time.Minute)}}})
	for i := 5; i <= 604; i++ {
		a.recordReset(resetSample{at: at.Add(time.Duration(i) * time.Second), windows: []resetWindow{{Name: "Primary", Pool: "spark", Left: fraction(1)}}})
	}
	a.recordReset(resetSample{at: at.Add(time.Minute), windows: []resetWindow{{Name: "Secondary", Left: fraction(1)}}})
	if !a.resets.choice("gpt", time.Now()).blockedUntil.IsZero() {
		t.Error("replay revived a recovered denial")
	}
	if !a.resets.choice("expired", time.Now()).blockedUntil.IsZero() {
		t.Error("replay revived an expired window")
	}
}

func TestResetHistoryOverflow(t *testing.T) {
	a := &Auth{}
	at := time.Now().Add(-11 * time.Minute)
	a.recordReset(resetSample{at: at, model: "a", windows: []resetWindow{{Name: "Primary", Model: "a", Left: fraction(0)}}})
	for i := 1; i <= 600; i++ {
		model := []string{"b", "c"}[i%2]
		a.recordReset(resetSample{at: at.Add(time.Duration(i) * time.Second), model: model, windows: []resetWindow{{Name: "Primary", Model: model, Left: fraction(1)}}})
	}
	a.recordReset(resetSample{at: at.Add(9 * time.Minute), windows: []resetWindow{{Pool: "spark", Name: "Primary", Left: fraction(1)}}})
	if a.resets.choice("a", time.Now()).blockedUntil.IsZero() {
		t.Error("unrelated late receipt lost an active limit")
	}
}

func TestResetCounterContinuity(t *testing.T) {
	a := &Auth{}
	now := time.Now()
	deadline := now.Add(10 * time.Minute)
	a.recordReset(resetSample{at: now.Add(-100 * time.Minute), windows: []resetWindow{{Name: "Primary", Reset: deadline}}})
	for i := 80; i >= 0; i -= 20 {
		a.recordReset(resetSample{at: now.Add(-time.Duration(i) * time.Minute), windows: []resetWindow{{Name: "Primary", Left: fraction(0)}}})
	}
	a.recordReset(resetSample{at: now.Add(-time.Minute), windows: []resetWindow{{Pool: "spark", Name: "Primary", Left: fraction(1)}}})
	if !a.resets.choice("gpt", now).blockedUntil.Equal(deadline) {
		t.Error("late response lost a calendar supported by continuous counters")
	}
}

func TestResetAllowanceExpiry(t *testing.T) {
	now := time.Now()
	a := &Auth{Provider: "codex"}
	h := resetHeaders(100, now.Add(24*time.Hour))
	h.Set("X-Codex-Allowed", "true")
	a.recordReset(resetSample{at: now, windows: nativeWindows("codex", collectQuotaSignals("codex", h), now)})
	// Streaming counter updates can omit the decision from the usage probe.
	at := now.Add(time.Minute)
	h = resetHeaders(100, now.Add(24*time.Hour))
	a.recordReset(resetSample{at: at, windows: nativeWindows("codex", collectQuotaSignals("codex", h), at)})
	if a.resets.choice("gpt", at).blockedUntil.After(at) {
		t.Fatal("partial counter update discarded fresh permission")
	}
	at = now.Add(46 * time.Minute)
	a.recordReset(resetSample{at: at, windows: nativeWindows("codex", collectQuotaSignals("codex", h), at)})
	if !a.resets.choice("gpt", at).blockedUntil.After(at) {
		t.Fatal("stale allowance masked a full window")
	}
	m := NewManager(nil, &RoundRobinSelector{}, nil)
	if _, err := m.Register(t.Context(), &Auth{ID: "a", Provider: "codex", Status: StatusActive}); err != nil {
		t.Fatal(err)
	}
	ctx := logging.WithResponseHeadersHolder(t.Context())
	logging.SetResponseHeaders(ctx, h)
	m.MarkResult(ctx, Result{Provider: "codex", AuthID: "a", Model: "gpt", Success: true})
	if got, _ := m.GetByID("a"); got.resets != nil {
		t.Fatal("default selector retained reset history")
	}
}

func TestResetCoolingOverride(t *testing.T) {
	now := time.Now()
	m := NewManager(nil, &EarliestResetSelector{}, nil)
	a := &Auth{ID: "test", Provider: "codex", Status: StatusActive}
	weekly := now.Add(time.Hour).Truncate(time.Second)
	a.Quota.ObserveResponseHeadersForProvider("codex", resetHeaders(100, weekly), now)
	for _, tc := range []struct {
		global   bool
		override any
		blocked  bool
	}{
		{true, nil, false}, {true, false, true}, {false, true, false}, {false, nil, true},
	} {
		m.SetConfig(&config.Config{DisableCooling: tc.global})
		a.Metadata = map[string]any{"disable_cooling": tc.override}
		c := m.resetChoice(a, "gpt", now)
		blocked, _, _ := m.routeBlock(t.Context(), a, "gpt", "gpt", now)
		if blocked != tc.blocked || m.ResetBlocked(a, "gpt", now) != tc.blocked || c.blockedUntil.After(now) != tc.blocked || !c.deadline.Equal(weekly) {
			t.Errorf("settings %+v: blocked=%t choice=%+v", tc, blocked, c)
		}
	}
}
