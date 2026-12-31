package copilot

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
)

const (
	Balance        = "balance"
	HydraFusion    = "hydrafusion"
	HydraFusionMax = "hydrafusion-max"
)

var FusionModels = [...]struct{ Model, Tier, Name string }{
	{FusionStandardModel, Balance, "Fusion Standard"},
	{FusionHighModel, HydraFusion, "Fusion High"},
	{FusionMaxModel, HydraFusionMax, "Fusion Max"},
}

type fusionTiers uint8

func tierMask(tier string) fusionTiers {
	for i, model := range FusionModels {
		if model.Tier == tier {
			return 1 << i
		}
	}
	return 0
}

func ModelTier(id string) string {
	for _, model := range FusionModels {
		if id == model.Model {
			return model.Tier
		}
	}
	return ""
}

func reservedModel(id string) bool {
	id = strings.TrimPrefix(id, ModelPrefix)
	return id == "auto" || ModelTier(ModelPrefix+id) != ""
}

type FusionStep struct {
	Role   string
	Route  Route
	Effort string
}

type FusionPlan struct {
	Pattern string
	Steps   []FusionStep
}

func (c *Catalog) fusionRoute(id string) (Route, bool) {
	m, ok := c.models[id]
	if !ok || reservedModel(id) || (len(m.Billing.RestrictedTo) != 0 && c.accountPlan != "" && !slices.Contains(m.Billing.RestrictedTo, c.accountPlan)) {
		return Route{}, false
	}
	info := registry.LookupStaticModelInfoByChannel(id, Provider)
	if info == nil {
		info = &registry.ModelInfo{ID: id, DisplayName: id}
	}
	if slices.Contains(m.Endpoints, Decisions) {
		m.Endpoints = slices.DeleteFunc(slices.Clone(m.Endpoints), func(endpoint string) bool { return endpoint == Decisions })
	}
	return m.route(info, false)
}

// SelectFusion resolves one user turn. A bad plan cannot grant access to a
// model outside this credential's catalog, including on local fallback.
func SelectFusion(ctx context.Context, client *http.Client, base, token string, catalog *Catalog, input AutoRequest, now func() time.Time, finalize func(*ojson.Doc), lookup *PlanLookup) (AutoSelection, error) {
	mode := input.Tier
	if !catalog.HasTier(mode) {
		return AutoSelection{}, HTTPError{http.StatusNotFound}
	}
	if token == "" || !TrustedAPI(base) {
		return AutoSelection{}, HTTPError{http.StatusUnauthorized}
	}
	doc := ojson.NewDocString(`{"plan_version":"2"}`)
	_ = doc.Set("prompt", input.Prompt)
	_ = doc.Set("fusion_mode", mode)
	finalize(doc)
	if doc.Get("fusion_mode").String() != mode || doc.Get("plan_version").Raw != `"2"` {
		return AutoSelection{}, AutoSelectionError{http.StatusBadRequest, "payload rules cannot change the requested mode or plan version"}
	}
	payload := doc.Bytes()
	for attempt := 0; ; attempt++ {
		req, err := routingRequest(ctx, strings.TrimRight(base, "/")+"/model/fusion", token, input.SessionID, payload)
		if err != nil {
			return AutoSelection{}, err
		}
		var raw json.RawMessage
		headers, err := doJSONWithHeaders(client, req, &raw)
		if ctx.Err() != nil {
			lookup.recordAttempt(ctx.Err(), "")
			return AutoSelection{}, ctx.Err()
		}
		if err == nil {
			if selected, ok := parseFusionPlanContext(ctx, raw, headers.Get("Copilot-Session-Token"), mode, catalog, now(), lookup); ok {
				lookup.recordAttempt(nil, "")
				return selected, nil
			}
			err = errInvalidJSON
		}
		lookup.recordAttempt(err, "invalid_plan")
		var status HTTPError
		if errors.As(err, &status) {
			if IsCredentialStatus(status.Code) {
				return AutoSelection{}, status
			}
			if status.Code == http.StatusServiceUnavailable && attempt == 0 {
				continue
			}
		}
		return catalog.fusionFallback(mode)
	}
}

func parseFusionPlan(raw []byte, header, mode string, catalog *Catalog, now time.Time, lookup *PlanLookup) (AutoSelection, bool) {
	return parseFusionPlanContext(context.Background(), raw, header, mode, catalog, now, lookup)
}

func parseFusionPlanContext(ctx context.Context, raw []byte, header, mode string, catalog *Catalog, now time.Time, lookup *PlanLookup) (AutoSelection, bool) {
	var wire struct {
		Mode    string          `json:"fusion_mode"`
		Pattern string          `json:"fusion_pattern"`
		Version string          `json:"plan_version"`
		Scores  json.RawMessage `json:"hydra_scores"`
		Session struct {
			Token     string          `json:"token"`
			ExpiresAt json.RawMessage `json:"expires_at"`
		} `json:"session"`
		Steps []struct {
			Role   string `json:"role"`
			Model  string `json:"model_id"`
			Effort string `json:"reasoning_effort"`
		} `json:"steps"`
	}
	if json.Unmarshal(raw, &wire) != nil || wire.Mode != mode || wire.Version != "2" {
		return AutoSelection{}, false
	}
	token := wire.Session.Token
	if !validSessionToken(token) || (header != "" && header != token) {
		return AutoSelection{}, false
	}
	expires, ok := parseAutoExpiry(ojson.ParseBytes(wire.Session.ExpiresAt))
	if !ok || !expires.After(now) {
		return AutoSelection{}, false
	}

	var roles []string
	switch wire.Pattern {
	case "solo":
		roles = []string{"generation"}
	case "cascade":
		roles = []string{"draft", "escalation", "repair"}
	case "critique":
		roles = []string{"draft", "critic", "revision"}
	default:
		return AutoSelection{}, false
	}
	if len(roles) != len(wire.Steps) {
		return AutoSelection{}, false
	}
	plan := &FusionPlan{Pattern: wire.Pattern}
	for i, step := range wire.Steps {
		route, ok := catalog.fusionRoute(step.Model)
		if !ok || step.Role != roles[i] {
			return AutoSelection{}, false
		}
		effort := step.Effort
		if effort != "" {
			level, recognized := thinking.ParseLevelSuffix(effort)
			if effort == "none" {
				level, recognized = thinking.LevelNone, true
				if route.Info.Thinking != nil && !slices.Contains(route.Info.Thinking.Levels, effort) {
					level = thinking.LevelMinimal
				}
			}
			if !recognized || strings.ToLower(effort) != effort {
				return AutoSelection{}, false
			}
			effort = string(thinking.ClampLevelContext(ctx, level, route.Info, Provider))
		}
		plan.Steps = append(plan.Steps, FusionStep{Role: step.Role, Route: route, Effort: effort})
	}
	return AutoSelection{Plan: plan, Route: plan.Steps[0].Route, SessionToken: token, ExpiresAt: expires, Scores: parseAutoScores(wire.Scores, lookup)}, true
}

// FusionPlanError is request-scoped. A bad plan must not cool down an account.
type FusionPlanError struct{ Detail string }

func (e FusionPlanError) Error() string       { return "copilot: /model/fusion " + e.Detail }
func (e FusionPlanError) StatusCode() int     { return http.StatusBadGateway }
func (e FusionPlanError) IsRequestStop() bool { return true }

// CLI 1.0.117 tries the mode's policy preferences, then its legacy preferences,
// then the executable catalog in CLI picker order. A fallback has no plan token.
func (c *Catalog) fusionFallback(mode string) (AutoSelection, error) {
	preferred := []string{"gpt-6.1-sol", "gpt-6-luna", "claude-opus-5.5", "gpt-6-astra", "gpt-5.6-sol", "gpt-5.6-luna", "gpt-5.6-terra", "claude-sonnet-5", "claude-opus-5", "mai-code-1.1-flash"}
	if mode == HydraFusionMax {
		preferred = []string{"claude-opus-5.5", "gpt-6-sol", "gpt-6-astra", "gpt-6-luna", "gpt-5.6-sol", "gpt-5.6-luna", "gpt-5.6-terra", "claude-opus-5", "mai-code-1.1-flash"}
	}
	for _, order := range [][]string{preferred, fusionPickerOrder, c.order} {
		for _, id := range order {
			if slices.Contains(fusionPickerExclusions, id) {
				continue
			}
			if route, ok := c.fusionRoute(id); ok {
				return AutoSelection{Route: route, ExpiresAt: c.ExpiresAt(), Plan: &FusionPlan{Pattern: "solo", Steps: []FusionStep{{Role: "generation", Route: route}}}}, nil
			}
		}
	}
	return AutoSelection{}, FusionPlanError{"invalid plan with no available fallback model for " + mode}
}

// Hidden, subagent-only and excluded entries in the 1.0.117 picker.
var fusionPickerExclusions = []string{
	"gpt-5.6-sol-fast", "copilot-search-a", "copilot-search-b", "copilot-search-c",
	"exec-agent-a", "exec-agent-b", "exec-agent-c", "gpt-41-copilot", "gpt-4.1",
	"gpt-4.1-2025-04-14", "gpt-5.4-nano", "gemini-2.5-pro", "grok-code-fast-1",
}

var fusionPickerOrder = []string{
	"claude-sonnet-5.5",
	"claude-sonnet-5",
	"claude-fable-5.2",
	"claude-fable-5.1",
	"claude-fable-5",
	"claude-opus-5.5",
	"claude-opus-4.8",
	"claude-opus-4.8-fast",
	"claude-sonnet-4.6",
	"claude-haiku-5.5",
	"claude-haiku-4.5",
	"gpt-6.2-sol",
	"gpt-6.2-astra",
	"gpt-6.1-sol",
	"gpt-6.1-terra",
	"gpt-6-sol",
	"gpt-6-luna",
	"gpt-6-astra",
	"gpt-5.6-sol",
	"gpt-5.6-luna",
	"gpt-5.3-codex",
	"mai-code-2",
	"mai-code-2-flash",
	"mai-code-1.1-flash",
	"gemini-4-neon",
	"gemini-4-hydrogen",
	"gemini-4-carbon",
	"gemini-4-argon",
	"gemini-3.8-flash",
	"grok-4.7",
	"grok-4.6",
	"kimi-k3",
}
