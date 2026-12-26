package auth

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	claudeOverageTestModel      = "claude-overage-test-scoped"
	claudeOverageTestOtherModel = "claude-overage-test-shared"
)

func claudeEpoch(at time.Time) string {
	return strconv.FormatInt(at.Unix(), 10)
}

// claudeOverageHeaders mirrors a 200 response Anthropic bills as extra usage:
// the model's own weekly window is exhausted until reset while the shared
// windows are not, and the overage billing period ends weeks later.
func claudeOverageHeaders(reset time.Time) http.Header {
	return http.Header{
		"anthropic-ratelimit-unified-status":               []string{"rejected"},
		"anthropic-ratelimit-unified-overage-in-use":       []string{"true"},
		"anthropic-ratelimit-unified-overage-status":       []string{"allowed"},
		"anthropic-ratelimit-unified-representative-claim": []string{"seven_day_overage_included"},
		"anthropic-ratelimit-unified-7d_oi-status":         []string{"rejected"},
		"anthropic-ratelimit-unified-7d_oi-utilization":    []string{"1.0"},
		"anthropic-ratelimit-unified-7d_oi-reset":          []string{claudeEpoch(reset)},
		"anthropic-ratelimit-unified-reset":                []string{claudeEpoch(reset)},
		"anthropic-ratelimit-unified-5h-status":            []string{"allowed"},
		"anthropic-ratelimit-unified-7d-status":            []string{"allowed_warning"},
		"anthropic-ratelimit-unified-7d-utilization":       []string{"0.93"},
		"anthropic-ratelimit-unified-overage-reset":        []string{claudeEpoch(reset.Add(10 * 24 * time.Hour))},
	}
}

// claudeSubscriptionHeaders mirrors a 200 response served from subscription quota.
func claudeSubscriptionHeaders() http.Header {
	return http.Header{
		"anthropic-ratelimit-unified-status":               []string{"allowed"},
		"anthropic-ratelimit-unified-representative-claim": []string{"seven_day"},
		"anthropic-ratelimit-unified-7d-status":            []string{"allowed"},
		"anthropic-ratelimit-unified-overage-status":       []string{"allowed"},
	}
}

type claudeOveragePool struct {
	t       *testing.T
	manager *Manager
	ids     []string
}

func newClaudeOveragePool(t *testing.T, selector Selector) *claudeOveragePool {
	t.Helper()
	manager := NewManager(nil, selector, nil)
	manager.RegisterExecutor(schedulerTestExecutor{provider: "claude"})
	prefix := strings.NewReplacer("/", "-", " ", "-").Replace(t.Name())
	pool := &claudeOveragePool{t: t, manager: manager}
	for _, suffix := range []string{"a", "b", "c"} {
		id := prefix + "-" + suffix
		if _, errRegister := manager.Register(WithSkipPersist(context.Background()), &Auth{ID: id, Provider: "claude", Status: StatusActive}); errRegister != nil {
			t.Fatalf("Register(%s): %v", id, errRegister)
		}
		registry.GetGlobalRegistry().RegisterClient(id, "claude", []*registry.ModelInfo{{ID: claudeOverageTestModel}, {ID: claudeOverageTestOtherModel}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		manager.RefreshSchedulerEntry(id)
		pool.ids = append(pool.ids, id)
	}
	return pool
}

// observe records a successful upstream response that arrived ago in the past.
// headers receives the time of that response.
func (p *claudeOveragePool) observe(index int, model string, ago time.Duration, headers func(observedAt time.Time) http.Header, opts cliproxyexecutor.Options) {
	p.t.Helper()
	observedAt := time.Now().Add(-ago)
	ctx := internallogging.WithResponseHeadersHolder(context.Background())
	internallogging.SetResponseHeaders(ctx, headers(observedAt))
	p.manager.MarkResult(ctx, Result{AuthID: p.ids[index], Provider: "claude", Model: model, Success: true, Options: opts})
	if ago == 0 {
		return
	}
	p.manager.mu.Lock()
	state := p.manager.auths[p.ids[index]].ModelStates[model]
	if state == nil {
		p.manager.mu.Unlock()
		p.t.Fatalf("model state %q not found for auth %q", model, p.ids[index])
	}
	state.Quota.ObservedAt = observedAt
	p.manager.mu.Unlock()
	p.manager.RefreshSchedulerEntry(p.ids[index])
}

func (p *claudeOveragePool) setPriority(index, priority int) {
	p.t.Helper()
	p.manager.mu.Lock()
	p.manager.auths[p.ids[index]].Attributes = map[string]string{"priority": strconv.Itoa(priority)}
	p.manager.mu.Unlock()
	p.manager.RefreshSchedulerEntry(p.ids[index])
}

func (p *claudeOveragePool) pick(mixed bool, model string, opts cliproxyexecutor.Options) int {
	p.t.Helper()
	var (
		picked  *Auth
		errPick error
	)
	if mixed {
		picked, _, _, errPick = p.manager.pickNextMixed(context.Background(), []string{"claude"}, model, opts, nil)
	} else {
		picked, _, errPick = p.manager.pickNext(context.Background(), "claude", model, opts, nil)
	}
	if errPick != nil {
		p.t.Fatalf("pick(%s): %v", model, errPick)
	}
	if picked == nil {
		p.t.Fatalf("pick(%s) returned nil auth", model)
	}
	index := slices.Index(p.ids, picked.ID)
	if index < 0 {
		p.t.Fatalf("pick(%s) returned unknown auth %q", model, picked.ID)
	}
	return index
}

// pickedAuths reports which auths a run of unbound requests reaches.
func (p *claudeOveragePool) pickedAuths(mixed bool, model string) []int {
	p.t.Helper()
	var picked []int
	for range 3 * len(p.ids) {
		if index := p.pick(mixed, model, cliproxyexecutor.Options{}); !slices.Contains(picked, index) {
			picked = append(picked, index)
		}
	}
	slices.Sort(picked)
	return picked
}

func TestManagerPrefersClaudeAuthsWithoutOverage(t *testing.T) {
	inOverage := func(observedAt time.Time) http.Header { return claudeOverageHeaders(observedAt.Add(24 * time.Hour)) }
	onSubscription := func(time.Time) http.Header { return claudeSubscriptionHeaders() }
	type observation struct {
		auth    int
		model   string
		ago     time.Duration
		headers func(time.Time) http.Header
	}
	cases := []struct {
		name      string
		observed  []observation
		pickModel string
		want      []int
	}{
		{name: "none in overage", pickModel: claudeOverageTestModel, want: []int{0, 1, 2}},
		{
			name:      "one in overage is skipped",
			observed:  []observation{{auth: 0, model: claudeOverageTestModel, headers: inOverage}},
			pickModel: claudeOverageTestModel,
			want:      []int{1, 2},
		},
		{
			name: "two in overage leave the third",
			observed: []observation{
				{auth: 0, model: claudeOverageTestModel, headers: inOverage},
				{auth: 2, model: claudeOverageTestModel, headers: inOverage},
			},
			pickModel: claudeOverageTestModel,
			want:      []int{1},
		},
		{
			name: "all in overage are still used",
			observed: []observation{
				{auth: 0, model: claudeOverageTestModel, headers: inOverage},
				{auth: 1, model: claudeOverageTestModel, headers: inOverage},
				{auth: 2, model: claudeOverageTestModel, headers: inOverage},
			},
			pickModel: claudeOverageTestModel,
			want:      []int{0, 1, 2},
		},
		{
			name:      "overage on one model leaves the other model alone",
			observed:  []observation{{auth: 0, model: claudeOverageTestModel, headers: inOverage}},
			pickModel: claudeOverageTestOtherModel,
			want:      []int{0, 1, 2},
		},
		{
			name: "response for another model keeps it",
			observed: []observation{
				{auth: 0, model: claudeOverageTestModel, headers: inOverage},
				{auth: 0, model: claudeOverageTestOtherModel, headers: onSubscription},
			},
			pickModel: claudeOverageTestModel,
			want:      []int{1, 2},
		},
		{
			name: "later response without overage clears it",
			observed: []observation{
				{auth: 0, model: claudeOverageTestModel, headers: inOverage},
				{auth: 0, model: claudeOverageTestModel, headers: onSubscription},
			},
			pickModel: claudeOverageTestModel,
			want:      []int{0, 1, 2},
		},
		{
			name:      "overage lasts until the window resets",
			observed:  []observation{{auth: 0, model: claudeOverageTestModel, ago: 23 * time.Hour, headers: inOverage}},
			pickModel: claudeOverageTestModel,
			want:      []int{1, 2},
		},
		{
			name:      "overage ends when the window resets",
			observed:  []observation{{auth: 0, model: claudeOverageTestModel, ago: 25 * time.Hour, headers: inOverage}},
			pickModel: claudeOverageTestModel,
			want:      []int{0, 1, 2},
		},
	}
	selectors := []struct {
		name string
		new  func() Selector
	}{
		{name: "round-robin", new: func() Selector { return &RoundRobinSelector{} }},
		{name: "fill-first", new: func() Selector { return &FillFirstSelector{} }},
		{name: "session-affinity", new: func() Selector { return NewSessionAffinitySelector(&RoundRobinSelector{}) }},
	}
	for _, selector := range selectors {
		for _, mixed := range []bool{false, true} {
			for _, tc := range cases {
				entry := "single"
				if mixed {
					entry = "mixed"
				}
				t.Run(selector.name+"/"+entry+"/"+tc.name, func(t *testing.T) {
					sel := selector.new()
					if stopper, ok := sel.(interface{ Stop() }); ok {
						defer stopper.Stop()
					}
					pool := newClaudeOveragePool(t, sel)
					for _, obs := range tc.observed {
						pool.observe(obs.auth, obs.model, obs.ago, obs.headers, cliproxyexecutor.Options{})
					}
					want := tc.want
					if _, fillFirst := sel.(*FillFirstSelector); fillFirst {
						want = want[:1]
					}
					if got := pool.pickedAuths(mixed, tc.pickModel); !slices.Equal(got, want) {
						t.Fatalf("picked auths = %v, want %v", got, want)
					}
				})
			}
		}
	}
}

func TestManagerPrefersOtherProviderOverClaudeOverage(t *testing.T) {
	const otherProvider = "claude-overage-test-other-provider"
	inOverage := func(observedAt time.Time) http.Header { return claudeOverageHeaders(observedAt.Add(24 * time.Hour)) }
	cases := []struct {
		name    string
		overage []int
		// want lists the picked auths: 0-2 are Claude auths, 3 belongs to the other provider.
		want []int
	}{
		{name: "none in overage", want: []int{0, 1, 2, 3}},
		{name: "one claude auth in overage is skipped", overage: []int{0}, want: []int{1, 2, 3}},
		{name: "every claude auth in overage leaves the other provider", overage: []int{0, 1, 2}, want: []int{3}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := newClaudeOveragePool(t, &RoundRobinSelector{})
			pool.manager.RegisterExecutor(schedulerTestExecutor{provider: otherProvider})
			otherID := pool.ids[0] + "-other"
			if _, errRegister := pool.manager.Register(WithSkipPersist(context.Background()), &Auth{ID: otherID, Provider: otherProvider, Status: StatusActive}); errRegister != nil {
				t.Fatalf("Register(%s): %v", otherID, errRegister)
			}
			registry.GetGlobalRegistry().RegisterClient(otherID, otherProvider, []*registry.ModelInfo{{ID: claudeOverageTestModel}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(otherID) })
			pool.manager.RefreshSchedulerEntry(otherID)
			pool.ids = append(pool.ids, otherID)
			for _, index := range tc.overage {
				pool.observe(index, claudeOverageTestModel, 0, inOverage, cliproxyexecutor.Options{})
			}

			var got []int
			for range 3 * len(pool.ids) {
				picked, _, _, errPick := pool.manager.pickNextMixed(context.Background(), []string{"claude", otherProvider}, claudeOverageTestModel, cliproxyexecutor.Options{}, nil)
				if errPick != nil {
					t.Fatalf("pick: %v", errPick)
				}
				if index := slices.Index(pool.ids, picked.ID); !slices.Contains(got, index) {
					got = append(got, index)
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("picked auths = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestManagerReadsClaudeOverageFromResponseHeaders(t *testing.T) {
	with := func(base http.Header, set map[string]string, remove ...string) http.Header {
		headers := base.Clone()
		for _, name := range remove {
			delete(headers, name)
		}
		for name, value := range set {
			headers[name] = []string{value}
		}
		return headers
	}
	const (
		inUse        = "anthropic-ratelimit-unified-overage-in-use"
		unifiedReset = "anthropic-ratelimit-unified-reset"
	)
	cases := []struct {
		name    string
		ago     time.Duration
		headers func(observedAt time.Time) http.Header
		// wantSkipped reports whether the auth is passed over for the other two.
		wantSkipped bool
	}{
		{
			name:        "overage in use",
			headers:     func(at time.Time) http.Header { return claudeOverageHeaders(at.Add(24 * time.Hour)) },
			wantSkipped: true,
		},
		{
			name: "overage in use ignores case and padding",
			headers: func(at time.Time) http.Header {
				return with(claudeOverageHeaders(at.Add(24*time.Hour)), map[string]string{inUse: " TRUE "})
			},
			wantSkipped: true,
		},
		{
			name: "canonical header casing",
			headers: func(at time.Time) http.Header {
				headers := http.Header{}
				for name, values := range claudeOverageHeaders(at.Add(24 * time.Hour)) {
					headers[http.CanonicalHeaderKey(name)] = values
				}
				return headers
			},
			wantSkipped: true,
		},
		{
			name:    "overage header absent",
			headers: func(at time.Time) http.Header { return with(claudeOverageHeaders(at.Add(24*time.Hour)), nil, inUse) },
		},
		{
			name: "overage header false",
			headers: func(at time.Time) http.Header {
				return with(claudeOverageHeaders(at.Add(24*time.Hour)), map[string]string{inUse: "false"})
			},
		},
		{
			name: "overage header garbage",
			headers: func(at time.Time) http.Header {
				return with(claudeOverageHeaders(at.Add(24*time.Hour)), map[string]string{inUse: "maybe"})
			},
		},
		{
			name:    "ends at the unified reset, not the later overage reset",
			ago:     2 * time.Hour,
			headers: func(at time.Time) http.Header { return claudeOverageHeaders(at.Add(time.Hour)) },
		},
		{
			name: "garbage reset is rechecked within the hour",
			ago:  30 * time.Minute,
			headers: func(at time.Time) http.Header {
				return with(claudeOverageHeaders(at.Add(24*time.Hour)), map[string]string{unifiedReset: "soon"})
			},
			wantSkipped: true,
		},
		{
			name: "garbage reset expires after the hour",
			ago:  2 * time.Hour,
			headers: func(at time.Time) http.Header {
				return with(claudeOverageHeaders(at.Add(24*time.Hour)), map[string]string{unifiedReset: "soon"})
			},
		},
		{
			name: "missing reset expires after the hour",
			ago:  2 * time.Hour,
			headers: func(at time.Time) http.Header {
				return with(claudeOverageHeaders(at.Add(24*time.Hour)), nil, unifiedReset)
			},
		},
		{
			name:    "reset beyond the longest window expires after the hour",
			ago:     2 * time.Hour,
			headers: func(at time.Time) http.Header { return claudeOverageHeaders(at.Add(30 * 24 * time.Hour)) },
		},
		{
			name:        "reset already past is rechecked within the hour",
			headers:     func(at time.Time) http.Header { return claudeOverageHeaders(at.Add(-time.Minute)) },
			wantSkipped: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := newClaudeOveragePool(t, &RoundRobinSelector{})
			pool.observe(0, claudeOverageTestModel, tc.ago, tc.headers, cliproxyexecutor.Options{})
			want := []int{0, 1, 2}
			if tc.wantSkipped {
				want = []int{1, 2}
			}
			if got := pool.pickedAuths(false, claudeOverageTestModel); !slices.Equal(got, want) {
				t.Fatalf("picked auths = %v, want %v", got, want)
			}
		})
	}
}

func TestManagerSessionAffinityUnboundRequestAvoidsClaudeOverage(t *testing.T) {
	requests := []struct {
		name string
		opts func(i int) cliproxyexecutor.Options
	}{
		{name: "new session", opts: func(i int) cliproxyexecutor.Options {
			return cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.DerivedSessionIDMetadataKey: fmt.Sprintf("new-session-%d", i)}}
		}},
		{name: "new session matched by content", opts: func(i int) cliproxyexecutor.Options {
			return cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatClaude,
				OriginalRequest: fmt.Appendf(nil, `{"system":"prompt %d","messages":[{"role":"user","content":"question %d"}]}`, i, i),
				Metadata:        map[string]any{},
			}
		}},
		{name: "no session", opts: func(int) cliproxyexecutor.Options { return cliproxyexecutor.Options{} }},
		{name: "count tokens", opts: func(int) cliproxyexecutor.Options {
			return cliproxyexecutor.Options{Metadata: map[string]any{countTokensOperationMetadataKey: true}}
		}},
	}
	pools := []struct {
		name string
		// preferred lists the auths in the higher priority tier.
		preferred []int
		overage   []int
		want      []int
	}{
		{name: "same priority", overage: []int{0}, want: []int{1, 2}},
		{name: "only a lower priority is without overage", preferred: []int{0, 1}, overage: []int{0, 1}, want: []int{2}},
		{name: "every auth is in overage", preferred: []int{0, 1}, overage: []int{0, 1, 2}, want: []int{0, 1}},
	}
	for _, rebindOn := range []string{SessionAffinityRebindOnAny, SessionAffinityRebindOnQuota, SessionAffinityRebindOnNever} {
		for _, entry := range []string{"single", "mixed"} {
			for _, request := range requests {
				for _, tc := range pools {
					t.Run(strings.Join([]string{rebindOn, entry, request.name, tc.name}, "/"), func(t *testing.T) {
						affinity := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: &RoundRobinSelector{}, TTL: time.Hour, RebindOn: rebindOn})
						defer affinity.Stop()
						pool := newClaudeOveragePool(t, affinity)
						for _, index := range tc.preferred {
							pool.setPriority(index, 10)
						}
						for _, index := range tc.overage {
							pool.observe(index, claudeOverageTestModel, 0, func(at time.Time) http.Header {
								return claudeOverageHeaders(at.Add(24 * time.Hour))
							}, cliproxyexecutor.Options{})
						}
						var got []int
						for i := range 6 {
							if index := pool.pick(entry == "mixed", claudeOverageTestModel, request.opts(i)); !slices.Contains(got, index) {
								got = append(got, index)
							}
						}
						slices.Sort(got)
						if !slices.Equal(got, tc.want) {
							t.Fatalf("picked auths = %v, want %v", got, tc.want)
						}
					})
				}
			}
		}
	}
}

func TestManagerSessionAffinityClaudeOverage(t *testing.T) {
	cases := []struct {
		name     string
		rebindOn string
		// overagePeers reports whether the two unbound auths are in overage too.
		overagePeers bool
		overageModel string
		wantMoved    bool
	}{
		{name: "moves to an auth without overage", rebindOn: SessionAffinityRebindOnAny, overageModel: claudeOverageTestModel, wantMoved: true},
		{name: "moves under rebind-on quota", rebindOn: SessionAffinityRebindOnQuota, overageModel: claudeOverageTestModel, wantMoved: true},
		{name: "stays when every auth is in overage", rebindOn: SessionAffinityRebindOnAny, overagePeers: true, overageModel: claudeOverageTestModel},
		{name: "stays when the overage is on another model", rebindOn: SessionAffinityRebindOnAny, overageModel: claudeOverageTestOtherModel},
		{name: "stays under rebind-on never", rebindOn: SessionAffinityRebindOnNever, overageModel: claudeOverageTestModel},
	}
	inOverage := func(observedAt time.Time) http.Header { return claudeOverageHeaders(observedAt.Add(24 * time.Hour)) }
	onSubscription := func(time.Time) http.Header { return claudeSubscriptionHeaders() }
	sessions := []struct {
		name string
		opts func() cliproxyexecutor.Options
	}{
		{name: "derived session", opts: func() cliproxyexecutor.Options {
			return cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.DerivedSessionIDMetadataKey: "overage-session"}}
		}},
		{name: "claude code session header", opts: func() cliproxyexecutor.Options {
			return cliproxyexecutor.Options{Headers: http.Header{"X-Claude-Code-Session-Id": {"overage-session"}}, Metadata: map[string]any{}}
		}},
	}
	for _, session := range sessions {
		for _, mixed := range []bool{false, true} {
			entry := "single"
			if mixed {
				entry = "mixed"
			}
			for _, tc := range cases {
				t.Run(session.name+"/"+entry+"/"+tc.name, func(t *testing.T) {
					affinity := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: &RoundRobinSelector{}, TTL: time.Hour, RebindOn: tc.rebindOn})
					defer affinity.Stop()
					pool := newClaudeOveragePool(t, affinity)
					opts := session.opts()

					bound := pool.pick(mixed, claudeOverageTestModel, opts)
					pool.observe(bound, claudeOverageTestModel, 0, onSubscription, opts)
					if got := pool.pick(mixed, claudeOverageTestModel, opts); got != bound {
						t.Fatalf("session bound to auth %d but next pick = %d", bound, got)
					}

					pool.observe(bound, tc.overageModel, 0, inOverage, opts)
					if tc.overagePeers {
						for index := range pool.ids {
							if index != bound {
								pool.observe(index, tc.overageModel, 0, inOverage, cliproxyexecutor.Options{})
							}
						}
					}

					next := pool.pick(mixed, claudeOverageTestModel, opts)
					if moved := next != bound; moved != tc.wantMoved {
						t.Fatalf("bound auth = %d, pick after overage = %d, want moved = %v", bound, next, tc.wantMoved)
					}
					if tc.wantMoved {
						pool.observe(next, claudeOverageTestModel, 0, onSubscription, opts)
					}
					for range 3 {
						if got := pool.pick(mixed, claudeOverageTestModel, opts); got != next {
							t.Fatalf("session did not stay on auth %d after overage handling: pick = %d", next, got)
						}
					}
				})
			}
		}
	}
}
