package main

import (
	"encoding/hex"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const maxWindowSeconds = 8 * 86400

type config struct {
	Priority []string `yaml:"priority_scopes"`
	Reserve  int      `yaml:"reserve_percent"`
	Throttle int      `yaml:"throttle_percent"`
}

type window struct {
	used  float64
	reset int64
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

func (p *policy) clear() {
	p.mu.Lock()
	defer p.mu.Unlock()
	clear(p.accounts)
	p.sweepAt = 0
}

// Usage callbacks may arrive out of order. Never lower a watermark within
// the same reset window, or replace a newer window with an older one.
func (p *policy) observe(u pluginapi.UsageRecord, now int64) {
	if u.AuthIndex == "" {
		return
	}
	var prefixes [2]string
	var usedSuffix, resetSuffix string
	var scale float64
	switch u.Provider {
	case "claude":
		prefixes = [2]string{"Anthropic-Ratelimit-Unified-5h", "Anthropic-Ratelimit-Unified-7d"}
		usedSuffix, resetSuffix, scale = "-Utilization", "-Reset", 100
	case "codex":
		prefixes = [2]string{"X-Codex-Primary", "X-Codex-Secondary"}
		usedSuffix, resetSuffix, scale = "-Used-Percent", "-Reset-At", 1
	default:
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if now >= p.sweepAt {
		for id, a := range p.accounts {
			if a.windows[0].reset <= now && a.windows[1].reset <= now {
				delete(p.accounts, id)
			}
		}
		p.sweepAt = now + 3600
	}
	for i, prefix := range prefixes {
		resetText := u.ResponseHeaders.Get(prefix + resetSuffix)
		reset, err := strconv.ParseInt(resetText, 10, 64)
		if u.Provider == "codex" && resetText == "" && !u.RequestedAt.IsZero() {
			// Some WebSocket events carry only a relative reset. Use the
			// completion time, not the time the queued callback happens to run.
			seconds, errSeconds := strconv.ParseInt(u.ResponseHeaders.Get(prefix+"-Reset-After-Seconds"), 10, 64)
			if errSeconds != nil || seconds <= 0 || seconds > maxWindowSeconds {
				continue
			}
			reset = u.RequestedAt.Add(u.Latency).Unix() + seconds
		} else if err != nil {
			continue
		}
		if reset <= now || reset > now+maxWindowSeconds {
			continue
		}
		used, err := strconv.ParseFloat(u.ResponseHeaders.Get(prefix+usedSuffix), 64)
		used *= scale
		if err != nil || math.IsNaN(used) || used < 0 || used > 100 {
			continue
		}
		a := p.accounts[u.AuthIndex]
		if a == nil {
			a = &account{}
			p.accounts[u.AuthIndex] = a
		}
		w := &a.windows[i]
		if reset > w.reset || (reset == w.reset && used > w.used) {
			*w = window{used, reset}
		}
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
	var blockedUntil int64
	var throttle bool
	for _, w := range a.windows {
		if w.reset <= now {
			continue
		}
		if w.used >= float64(100-p.cfg.Reserve) {
			blockedUntil = max(blockedUntil, w.reset)
		}
		if w.used >= float64(100-p.cfg.Throttle) {
			throttle = true
		}
	}
	if blockedUntil == 0 {
		if !throttle || (requestID != "" && requestID == a.lastRequest) {
			return allow
		}
		if now >= a.next {
			a.next = now + 10
			a.lastRequest = requestID
			return allow
		}
		blockedUntil = a.next
	}
	return pluginapi.RequestInterceptResponse{
		Terminate:       true,
		TerminateScope:  "credential",
		StatusCode:      http.StatusTooManyRequests,
		ResponseHeaders: http.Header{"Retry-After": {strconv.FormatInt(blockedUntil-now, 10)}, "Content-Type": {"application/json"}},
		ResponseBody:    []byte(`{"error":{"type":"rate_limit_error","message":"Shared quota temporarily limited"}}`),
	}
}
