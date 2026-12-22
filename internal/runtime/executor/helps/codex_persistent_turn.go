package helps

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

const (
	codexPersistentBudget = 24 * time.Hour
	// Keep the cutoff for one more budget window so late tool results do not restart the turn.
	codexPersistentCacheTTL = 2 * codexPersistentBudget
)

// Hash only user messages through the start of this turn. An SDK replay
// may encode the initial string as a single input_text content part.
func (turn *CodexPersistentTurn) key(req cliproxyexecutor.Request, opts cliproxyexecutor.Options, items []ojson.Result, user int) string {
	if user < 0 || user >= len(items) || items[user].Get("role").String() != "user" {
		return ""
	}
	scope := codexSessionScope(req, opts)
	if scope == "" {
		// SDK clients need not send a custom session header. Bind the first
		// tool call to the start time once its upstream ID becomes available.
		caller := codexCallerHash(req, opts)
		if caller == "" {
			return ""
		}
		prefix := "cpa:codex:persistent:call:v1:" + caller + ":" + kvstore.HashKeyPart(req.Model) + ":"
		if id := firstPersistentToolCall(items[user+1:]); id != "" {
			return prefix + kvstore.HashKeyPart(id)
		}
		turn.callScope = prefix
		return ""
	}
	hash := sha256.New()
	// Preserve the v1 session key: SDK turns have a fixed budget and no refresh interval.
	_, _ = fmt.Fprintf(hash, "%s\x00%s\x00%d\x00%d", opts.SourceFormat, req.Model, codexPersistentBudget, 0)
	for _, item := range items[:user+1] {
		if item.Get("role").String() != "user" {
			continue
		}
		content := item.Get("content")
		if content.IsArray() && content.Get("#").Int() == 1 && content.Get("0.type").String() == "input_text" {
			content = content.Get("0.text")
		}
		_, _ = hash.Write([]byte{0})
		_, _ = hash.Write([]byte(content.Raw))
	}
	return fmt.Sprintf("cpa:codex:persistent:v1:%s:%x", scope, hash.Sum(nil))
}

func firstPersistentToolCall(items []ojson.Result) string {
	for _, item := range items {
		switch item.Get("type").String() {
		case "function_call", "custom_tool_call", "computer_call", "shell_call", "apply_patch_call":
			if id := item.Get("call_id"); id.Type == ojson.String && id.String() != "" {
				return id.String()
			}
		}
	}
	return ""
}

// RememberToolCall links a full, stateless SDK replay to its original deadline.
// No request or response content is stored. A storage failure cannot invalidate
// a completed upstream response.
func (turn *CodexPersistentTurn) RememberToolCall(completed []byte) {
	persistentClock.rememberToolCall(turn, completed)
}

func (c *codexPersistentClock) rememberToolCall(turn *CodexPersistentTurn, completed []byte) {
	if turn == nil || turn.started.IsZero() {
		return
	}
	id := firstPersistentToolCall(ojson.GetBytesNoCopy(completed, "response.output").Array())
	if id == "" {
		return
	}
	key := turn.callScope + kvstore.HashKeyPart(id)
	if _, err := c.start(context.Background(), key, turn.started, codexPersistentCacheTTL, false); err != nil {
		log.Warn("codex: could not retain persistent tool deadline")
	}
}

type codexPersistentClock struct {
	current func() (kvstore.KVClient, bool, error)
	now     func() time.Time
	mu      sync.Mutex
	expires map[string]time.Time
}

const maxPersistentTurns = 4096

var persistentClock = codexPersistentClock{current: kvstore.CurrentKVClient, now: time.Now}

// SET NX makes concurrent requests on different CPA nodes agree on one
// start time. Token counting only reads existing entries.
func (c *codexPersistentClock) start(ctx context.Context, key string, now time.Time, ttl time.Duration, readOnly bool) (time.Time, error) {
	if key == "" {
		return now, nil
	}
	client, enabled, err := c.current()
	if err != nil {
		return time.Time{}, fmt.Errorf("codex persistent clock: %w", err)
	}
	if enabled {
		if client == nil {
			return time.Time{}, fmt.Errorf("codex persistent clock storage unavailable")
		}
		if !readOnly {
			won, errSet := client.KVSetNX(ctx, key, []byte(strconv.FormatInt(now.Unix(), 10)), ttl)
			if errSet != nil {
				return time.Time{}, fmt.Errorf("start codex persistent turn: %w", errSet)
			}
			if won {
				return now, nil
			}
		}
		value, found, errGet := client.KVGet(ctx, key)
		if errGet != nil {
			return time.Time{}, fmt.Errorf("read codex persistent turn: %w", errGet)
		}
		if !found {
			return now, nil
		}
		seconds, errParse := strconv.ParseInt(string(value), 10, 64)
		if errParse != nil {
			return time.Time{}, fmt.Errorf("invalid codex persistent turn start")
		}
		return time.Unix(seconds, 0).UTC(), nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if expiry := c.expires[key]; now.Before(expiry) {
		return expiry.Add(-ttl), nil
	}
	if readOnly {
		return now, nil
	}
	if c.expires == nil {
		c.expires = make(map[string]time.Time)
	}
	if len(c.expires) >= maxPersistentTurns {
		var earliest string
		for id, expiry := range c.expires {
			if !now.Before(expiry) {
				delete(c.expires, id)
			} else if earliest == "" || expiry.Before(c.expires[earliest]) {
				earliest = id
			}
		}
		if len(c.expires) >= maxPersistentTurns {
			delete(c.expires, earliest)
		}
	}
	c.expires[key] = now.Add(ttl)
	return now, nil
}
