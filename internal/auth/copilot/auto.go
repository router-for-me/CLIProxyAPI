package copilot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
)

// AutoMetadata contains account-specific routing entitlements from /meta.
type AutoMetadata struct {
	accountPlan string
	Enabled     *bool  `json:"enabled"`
	DefaultTier string `json:"default_tier"`
	Tiers       []struct {
		ID      string `json:"id"`
		Enabled *bool  `json:"enabled"`
		Status  struct {
			Enabled *bool  `json:"enabled"`
			State   string `json:"state"`
		} `json:"status"`
	} `json:"tiers"`
}

func (m AutoMetadata) enabledTiers() fusionTiers {
	var enabled fusionTiers
	if m.Enabled != nil && !*m.Enabled {
		return enabled
	}
	for _, tier := range m.Tiers {
		if (tier.Enabled != nil && !*tier.Enabled) || (tier.Status.Enabled != nil && !*tier.Status.Enabled) ||
			(tier.Status.State != "" && tier.Status.State != "enabled") {
			continue
		}
		if tier.Enabled != nil || tier.Status.Enabled != nil || tier.Status.State == "enabled" {
			enabled |= tierMask(tier.ID)
		}
	}
	return enabled
}

func FetchAutoMetadata(ctx context.Context, client *http.Client, base, token, githubToken string) (AutoMetadata, error) {
	if !TrustedAPI(base) {
		return AutoMetadata{}, fmt.Errorf("copilot: untrusted metadata endpoint")
	}
	var meta struct {
		Auto AutoMetadata `json:"auto"`
	}
	err := RequestJSON(ctx, client, strings.TrimRight(base, "/")+"/meta", token, nil, &meta)
	if err == nil && meta.Auto.enabledTiers() != 0 && githubToken != "" {
		var user struct {
			Plan string `json:"copilot_plan"`
		}
		if RequestJSON(ctx, client, githubAPI+"/copilot_internal/user", githubToken, nil, &user) == nil {
			switch user.Plan {
			case "individual":
				meta.Auto.accountPlan = "pro"
			case "individual_pro":
				meta.Auto.accountPlan = "pro_plus"
			case "individual_max":
				meta.Auto.accountPlan = "max"
			default:
				meta.Auto.accountPlan = user.Plan
			}
		}
	}
	return meta.Auto, err
}

type AutoRequest struct {
	SessionID string     `json:"-"`
	Tier      string     `json:"tier"`
	Prompt    string     `json:"prompt"`
	HasImage  bool       `json:"has_image"`
	Drift     *AutoDrift `json:"multi_turn,omitempty"`
	RL        AutoRL     `json:"hydra_rl_multi_turn"`
	Fusion    bool       `json:"fusion"`
}

type AutoDrift struct {
	Intent           string      `json:"routing_intent"`
	TurnsSinceAnchor int         `json:"turns_since_anchor"`
	SkipWindow       *int        `json:"current_skip_window,omitempty"`
	Anchor           *AutoScores `json:"anchor_cap_vector,omitempty"`
}

type AutoRL struct {
	StateToken string `json:"state_token,omitempty"`
	SkipTurns  int    `json:"skip_turns,omitempty"`
	Advance    *bool  `json:"advance,omitempty"`
}

const autoRLMaxSkip = 7

type AutoScores struct {
	Reasoning float64 `json:"reasoning"`
	CodeGen   float64 `json:"code_gen"`
	Debugging float64 `json:"debugging"`
	ToolUse   float64 `json:"tool_use"`
}

func parseAutoScores(raw json.RawMessage, lookup *PlanLookup) *AutoScores {
	if scores := ojson.ParseBytes(raw); scores.IsObject() {
		var score AutoScores
		if scores.Get("reasoning").Type == ojson.Number && scores.Get("code_gen").Type == ojson.Number &&
			scores.Get("debugging").Type == ojson.Number && scores.Get("tool_use").Type == ojson.Number && json.Unmarshal(raw, &score) == nil {
			return &score
		}
	}
	if lookup != nil {
		lookup.ScoresStatus = "invalid"
		if len(raw) == 0 {
			lookup.ScoresStatus = "missing"
		}
	}
	return nil
}

type AutoPolicy struct {
	Enabled            bool       `json:"enabled"`
	AnchorSkip         int        `json:"anchor_skip"`
	InitialSkip        int        `json:"initial_skip"`
	MaxSkip            int        `json:"max_skip"`
	BackoffCoefficient float64    `json:"backoff_coefficient"`
	EscalateThreshold  float64    `json:"escalate_threshold"`
	Sigma              AutoScores `json:"sigma"`
	ContextWindow      int        `json:"context_window"`
}

func (p AutoPolicy) DriftDistance(old, candidate AutoScores) float64 {
	var distance float64
	for _, dim := range [4][3]float64{
		{old.Reasoning, candidate.Reasoning, p.Sigma.Reasoning},
		{old.CodeGen, candidate.CodeGen, p.Sigma.CodeGen},
		{old.Debugging, candidate.Debugging, p.Sigma.Debugging},
		{old.ToolUse, candidate.ToolUse, p.Sigma.ToolUse},
	} {
		delta := max(0, dim[1]-dim[0]) / dim[2]
		distance += delta * delta
	}
	return math.Sqrt(distance)
}

var defaultAutoPolicy = AutoPolicy{
	Enabled: true, InitialSkip: 2, MaxSkip: 32, BackoffCoefficient: 2, EscalateThreshold: 2,
	Sigma: AutoScores{Reasoning: 0.104, CodeGen: 0.141, Debugging: 0.153, ToolUse: 0.148}, ContextWindow: 5,
}

type AutoSelection struct {
	Plan         *FusionPlan
	Route        Route
	SessionToken string
	ExpiresAt    time.Time
	Scores       *AutoScores
	Policy       AutoPolicy
	RL           AutoRL
}

// PlanLookup describes the routing service calls made for a single selection.
type PlanLookup struct {
	Attempts     int
	RetryReason  string
	Reason       string
	HTTPStatus   int
	ScoresStatus string
}

func (l *PlanLookup) recordAttempt(err error, invalidReason string) {
	if l == nil {
		return
	}
	l.Attempts++
	l.RetryReason = l.Reason
	if l.HTTPStatus != 0 {
		l.RetryReason = fmt.Sprintf("upstream_%d", l.HTTPStatus)
	}
	l.Reason, l.HTTPStatus = "", 0
	var status HTTPError
	switch {
	case err == nil:
	case errors.As(err, &status):
		l.Reason, l.HTTPStatus = "upstream_http", status.Code
	case errors.Is(err, errInvalidJSON):
		l.Reason = invalidReason
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		l.Reason = "context_done"
	default:
		l.Reason = "transport_error"
	}
}

// AutoSelectionError covers route discovery only. It is request-scoped so a
// failed selection cannot trigger inference retries or cool down the model.
type AutoSelectionError struct {
	Status int
	Detail string
}

func (e AutoSelectionError) Error() string       { return "copilot: Fusion routing " + e.Detail }
func (e AutoSelectionError) StatusCode() int     { return e.Status }
func (e AutoSelectionError) IsRequestStop() bool { return true }

// ContinuationErrorMetadataKey defers a lookup error for a name whose provider
// and Fusion tier are only known after Home dispatch.
const ContinuationErrorMetadataKey = "_copilot_continuation_error"

func SelectAuto(ctx context.Context, client *http.Client, base, token string, catalog *Catalog, input AutoRequest, now func() time.Time, finalize func(*ojson.Doc), lookup *PlanLookup) (AutoSelection, error) {
	if token == "" || !TrustedAPI(base) {
		return AutoSelection{}, AutoSelectionError{http.StatusUnauthorized, "requires a usable Copilot credential"}
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return AutoSelection{}, AutoSelectionError{http.StatusBadRequest, "could not encode request"}
	}
	doc := ojson.NewDoc(payload)
	finalize(doc)
	if doc.Get("tier").String() != Balance || doc.Get("fusion").Type != ojson.True {
		return AutoSelection{}, AutoSelectionError{http.StatusBadRequest, "payload rules cannot change the Fusion tier"}
	}
	payload = doc.Bytes()
	for attempt := range 2 {
		req, errRequest := routingRequest(ctx, strings.TrimRight(base, "/")+"/auto", token, input.SessionID, payload)
		if errRequest != nil {
			return AutoSelection{}, AutoSelectionError{http.StatusBadGateway, "could not construct request"}
		}
		var raw json.RawMessage
		err = doJSON(client, req, &raw)
		if err == nil {
			if selection, valid := parseAutoSelection(raw, catalog, now(), lookup); valid {
				lookup.recordAttempt(nil, "")
				return selection, nil
			}
			err = errInvalidJSON
		}
		if errCtx := ctx.Err(); errCtx != nil {
			lookup.recordAttempt(errCtx, "")
			return AutoSelection{}, errCtx
		}
		lookup.recordAttempt(err, "invalid_selection")
		var status HTTPError
		if errors.As(err, &status) {
			if IsCredentialStatus(status.Code) {
				return AutoSelection{}, status
			}
			if status.Code == http.StatusServiceUnavailable && attempt == 0 {
				continue
			}
			return AutoSelection{}, AutoSelectionError{status.Code, fmt.Sprintf("selection returned HTTP %d", status.Code)}
		}
		if !errors.Is(err, errInvalidJSON) {
			return AutoSelection{}, AutoSelectionError{http.StatusBadGateway, "selection request failed"}
		}
	}
	return AutoSelection{}, AutoSelectionError{http.StatusBadGateway, "returned an invalid selection response"}
}

func parseAutoSelection(raw []byte, catalog *Catalog, now time.Time, lookup *PlanLookup) (AutoSelection, bool) {
	var wire struct {
		Model        Model           `json:"selected_model"`
		SessionToken string          `json:"session_token"`
		ExpiresAt    json.RawMessage `json:"expires_at"`
		Scores       json.RawMessage `json:"hydra_scores"`
		Policy       json.RawMessage `json:"multi_turn"`
		RL           json.RawMessage `json:"hydra_rl_multi_turn"`
	}
	if json.Unmarshal(raw, &wire) != nil || !validSessionToken(wire.SessionToken) {
		return AutoSelection{}, false
	}
	expires, valid := parseAutoExpiry(ojson.ParseBytes(wire.ExpiresAt))
	if !valid || !expires.After(now) {
		return AutoSelection{}, false
	}
	route, ok := wire.Model.AutoRoute(catalog)
	if !ok {
		return AutoSelection{}, false
	}
	sel := AutoSelection{Route: route, SessionToken: wire.SessionToken, ExpiresAt: expires}
	if len(wire.RL) != 0 && (json.Unmarshal(wire.RL, &sel.RL) != nil || strings.TrimSpace(sel.RL.StateToken) == "" || sel.RL.SkipTurns < 0 || sel.RL.SkipTurns > autoRLMaxSkip) {
		return AutoSelection{}, false
	}
	sel.Policy = defaultAutoPolicy
	if len(wire.Policy) != 0 && (!ojson.ParseBytes(wire.Policy).IsObject() || json.Unmarshal(wire.Policy, &sel.Policy) != nil) {
		return AutoSelection{}, false
	}
	if sel.Policy.Enabled {
		sel.Scores = parseAutoScores(wire.Scores, lookup)
	} else if lookup != nil {
		lookup.ScoresStatus = "policy_disabled"
	}
	sel.Policy.normalize()
	return sel, true
}

func (p *AutoPolicy) normalize() {
	defaults := defaultAutoPolicy
	p.AnchorSkip = max(p.AnchorSkip, 0)
	if p.InitialSkip < 0 {
		p.InitialSkip = defaults.InitialSkip
	}
	if p.MaxSkip < 0 {
		p.MaxSkip = defaults.MaxSkip
	}
	p.MaxSkip = max(p.MaxSkip, p.InitialSkip)
	if p.BackoffCoefficient < 1 {
		p.BackoffCoefficient = defaults.BackoffCoefficient
	}
	if p.EscalateThreshold <= 0 {
		p.EscalateThreshold = defaults.EscalateThreshold
	}
	if p.ContextWindow < 0 {
		p.ContextWindow = defaults.ContextWindow
	}
	for _, dim := range []struct {
		target   *float64
		fallback float64
	}{
		{&p.Sigma.Reasoning, defaults.Sigma.Reasoning},
		{&p.Sigma.CodeGen, defaults.Sigma.CodeGen},
		{&p.Sigma.Debugging, defaults.Sigma.Debugging},
		{&p.Sigma.ToolUse, defaults.Sigma.ToolUse},
	} {
		if *dim.target <= 0 {
			*dim.target = dim.fallback
		}
	}
}

func parseAutoExpiry(value ojson.Result) (time.Time, bool) {
	switch value.Type {
	case ojson.Number:
		seconds, err := strconv.ParseInt(value.Raw, 10, 64)
		return time.Unix(seconds, 0), err == nil
	case ojson.String:
		t, err := time.Parse(time.RFC3339Nano, value.String())
		return t, err == nil
	default:
		return time.Time{}, false
	}
}

func validSessionToken(token string) bool {
	return token != "" && strings.IndexFunc(token, func(r rune) bool { return r <= ' ' || r > '~' }) == -1
}

func routingRequest(ctx context.Context, endpoint, token, sessionID string, payload []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	setJSONHeaders(req.Header, token)
	req.Header.Set("User-Agent", CLIUserAgent+" client/github/cli")
	req.Header.Set("Editor-Version", CLIEditor)
	req.Header.Set("Copilot-Integration-Id", "copilot-developer-cli")
	req.Header.Set("Copilot-Harness-Id", "copilot-sdk")
	req.Header.Set("X-GitHub-Api-Version", "2026-08-01")
	req.Header.Set("Openai-Intent", "conversation-agent")
	req.Header.Set("X-Initiator", "user")
	req.Header.Set("X-Interaction-Type", "conversation-agent")
	req.Header.Set("X-Interaction-Id", sessionID)
	req.Header.Set("X-Client-Session-Id", sessionID)
	req.Header.Set("X-Agent-Task-Id", uuid.NewString())
	if req.URL.Path == "/model/fusion" {
		req.Header.Set("X-Request-Id", "fusion-"+uuid.NewString()+":route")
	}
	req.Header.Set("Content-Type", "application/json")
	return req, nil
}
