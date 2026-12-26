package main

import (
	"encoding/hex"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	maxWindowSeconds = 8 * 86400
	throttleSeconds  = 10
)

type config struct {
	Priority []string `yaml:"priority_scopes"`
	Reserve  int      `yaml:"reserve_percent"`
	Throttle int      `yaml:"throttle_percent"`
}

type window struct {
	used      float64
	reset     int64
	estimated bool
}

type account struct {
	windows     [2]window
	next        int64
	lastRequest string
}

type policy struct {
	mu       sync.Mutex
	cfg      config
	accounts map[string]*account
	sweepAt  int64
}

func (p *policy) configure(cfg config) error {
	if cfg.Reserve < 1 || cfg.Throttle < cfg.Reserve || cfg.Throttle > 100 {
		return fmt.Errorf("expected 1 <= reserve_percent <= throttle_percent <= 100")
	}
	if len(cfg.Priority) == 0 {
		return fmt.Errorf("priority_scopes requires at least one caller scope")
	}
	for _, scope := range cfg.Priority {
		if _, err := hex.DecodeString(scope); err != nil || len(scope) != 64 || strings.ToLower(scope) != scope {
			return fmt.Errorf("priority_scopes must contain lowercase SHA-256 digests")
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cfg = cfg
	if p.accounts == nil {
		p.accounts = make(map[string]*account)
	}
	return nil
}

// readWindow converts provider-specific counters to a percentage and a Unix reset time.
func readWindow(u *pluginapi.UsageRecord, prefix string, now int64) window {
	h := u.ResponseHeaders
	usedKey, resetKey, scale := "-Used-Percent", "-Reset-At", 1.0
	if u.Provider == "claude" {
		usedKey, resetKey, scale = "-Utilization", "-Reset", 100
	}
	used, err := strconv.ParseFloat(h.Get(prefix+usedKey), 64)
	used *= scale
	if err != nil || math.IsNaN(used) || used < 0 || used > 100 {
		return window{}
	}
	text := h.Get(prefix + resetKey)
	var reset int64
	if text == "" && u.Provider == "codex" && !u.RequestedAt.IsZero() {
		// Relative WebSocket resets start at completion, not callback delivery.
		seconds, errSeconds := strconv.ParseInt(h.Get(prefix+"-Reset-After-Seconds"), 10, 64)
		if errSeconds != nil || seconds <= 0 || seconds > maxWindowSeconds {
			return window{}
		}
		reset = u.RequestedAt.Add(u.Latency).Unix() + seconds
	} else {
		reset, err = strconv.ParseInt(text, 10, 64)
	}
	if err != nil || reset <= now || reset > now+maxWindowSeconds {
		return window{}
	}
	return window{used: used, reset: reset, estimated: text == ""}
}

func (p *policy) observe(u pluginapi.UsageRecord, now int64) {
	var samples [2]window
	switch u.Provider {
	case "claude":
		samples[0] = readWindow(&u, "Anthropic-Ratelimit-Unified-5h", now)
		samples[1] = readWindow(&u, "Anthropic-Ratelimit-Unified-7d", now)
	case "codex":
		samples[0] = readWindow(&u, "X-Codex-Primary", now)
		samples[1] = readWindow(&u, "X-Codex-Secondary", now)
	}
	if u.AuthIndex == "" || samples == [2]window{} {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if now >= p.sweepAt {
		maps.DeleteFunc(p.accounts, func(_ string, a *account) bool { return max(a.windows[0].reset, a.windows[1].reset) <= now })
		p.sweepAt = now + 3600
	}
	a := p.accounts[u.AuthIndex]
	if a == nil {
		a = &account{}
		p.accounts[u.AuthIndex] = a
	}
	for i, sample := range samples {
		a.windows[i].merge(sample, now)
	}
}

// Absolute resets identify windows. Relative resets drift with completion
// latency, so keep the peak and prefer an exact reset or the earliest estimate.
func (w *window) merge(sample window, now int64) {
	if sample.reset == 0 {
		return
	}
	switch {
	case w.reset <= now:
		*w = sample
	case w.estimated || sample.estimated:
		peak := max(w.used, sample.used)
		if !sample.estimated || (w.estimated && sample.reset < w.reset) {
			*w = sample
		}
		w.used = peak
	case sample.reset > w.reset || (sample.reset == w.reset && sample.used > w.used):
		*w = sample
	}
}

func (p *policy) admit(index, scope, requestID string, now int64) pluginapi.RequestInterceptResponse {
	p.mu.Lock()
	defer p.mu.Unlock()
	var allow pluginapi.RequestInterceptResponse
	a := p.accounts[index]
	if a == nil || slices.Contains(p.cfg.Priority, scope) {
		return allow
	}
	var blockedUntil, throttleUntil int64
	for _, w := range a.windows {
		if w.reset <= now {
			continue
		}
		remaining := 100 - w.used
		if remaining <= float64(p.cfg.Reserve) {
			blockedUntil = max(blockedUntil, w.reset)
		}
		if remaining <= float64(p.cfg.Throttle) {
			throttleUntil = max(throttleUntil, w.reset)
		}
	}
	if blockedUntil == 0 {
		if throttleUntil == 0 || (now < a.next && requestID != "" && requestID == a.lastRequest) {
			return allow
		}
		if now >= a.next {
			a.next = min(now+throttleSeconds, throttleUntil)
			a.lastRequest = requestID
			return allow
		}
		blockedUntil = min(a.next, throttleUntil)
	}
	return pluginapi.RequestInterceptResponse{
		Terminate:      true,
		TerminateScope: "credential",
		StatusCode:     http.StatusTooManyRequests,
		ResponseHeaders: http.Header{
			"Retry-After":  {strconv.FormatInt(blockedUntil-now, 10)},
			"Content-Type": {"application/json"},
		},
		ResponseBody: []byte(`{"error":{"type":"rate_limit_error","message":"Shared quota temporarily limited"}}`),
	}
}
