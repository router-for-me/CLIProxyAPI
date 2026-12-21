// Package modelcatalog parses provider model metadata shared by CPA and Home.
package modelcatalog

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/MoeForge/moego/json"
)

// CodexClientModels is an immutable index of one Codex client catalog.
// Its zero value provides no defaults.
type CodexClientModels struct {
	responsesLite  map[string]bool
	thinkingLevels map[string][]string
	effortUpdates  map[string]bool
	persistent     map[string]CodexPersistentTemplate
}

// ParseCodexClientModels validates the client templates and indexes their capabilities.
func ParseCodexClientModels(data []byte) (CodexClientModels, error) {
	var payload struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return CodexClientModels{}, fmt.Errorf("decode Codex client model catalog: %w", err)
	}
	if len(payload.Models) == 0 {
		return CodexClientModels{}, fmt.Errorf("Codex client model catalog has no models")
	}
	index := CodexClientModels{
		responsesLite:  make(map[string]bool, len(payload.Models)),
		thinkingLevels: make(map[string][]string, len(payload.Models)),
		effortUpdates:  make(map[string]bool, len(payload.Models)),
		persistent:     make(map[string]CodexPersistentTemplate),
	}
	for i, model := range payload.Models {
		slug, err := requiredCodexClientModelString(model, "slug")
		if err != nil {
			return CodexClientModels{}, fmt.Errorf("Codex client model catalog models[%d]: %w", i, err)
		}
		if _, exists := index.effortUpdates[slug]; exists {
			return CodexClientModels{}, fmt.Errorf("Codex client model catalog contains duplicate slug %q", slug)
		}
		levels, errValidate := validateCodexClientModel(model)
		if errValidate != nil {
			return CodexClientModels{}, fmt.Errorf("Codex client model catalog model %q: %w", slug, errValidate)
		}
		const effortUpdatesField = "supports_reasoning_effort_updates"
		raw, exists := model[effortUpdatesField]
		supported, ok := raw.(bool)
		if exists && !ok {
			return CodexClientModels{}, fmt.Errorf("Codex client model catalog model %q: field %q must be a boolean", slug, effortUpdatesField)
		}
		index.effortUpdates[slug] = supported
		key := strings.ToLower(slug)
		index.thinkingLevels[key] = levels
		if template, ok := codexPersistentTemplate(model); ok {
			index.persistent[key] = template
		}
		if lite, _ := model["use_responses_lite"].(bool); lite {
			index.responsesLite[key] = true
		}
	}
	return index, nil
}

// SupportsConfigurationUpdate reports whether the exact upstream slug accepts effort updates.
func (c CodexClientModels) SupportsConfigurationUpdate(slug string) bool {
	return c.effortUpdates[strings.TrimSpace(slug)]
}

// CodexPlanModel exposes the upstream ID and a pointer to the model's own capability flag.
type CodexPlanModel[T any] interface {
	*T
	CodexEffortFields() (string, *bool)
}

// CodexPlans holds the OAuth sections of a general model catalog.
type CodexPlans[T any, M CodexPlanModel[T]] struct {
	CodexFree []M `json:"codex-free"`
	CodexTeam []M `json:"codex-team"`
	CodexPlus []M `json:"codex-plus"`
	CodexPro  []M `json:"codex-pro"`
}

// ApplyCodexEffortUpdates replaces legacy plan flags with client template capabilities.
// Only changed entries and their slices are copied, preserving earlier snapshots.
func (p *CodexPlans[T, M]) ApplyCodexEffortUpdates(client CodexClientModels) bool {
	changed := false
	for _, plan := range []*[]M{&p.CodexFree, &p.CodexTeam, &p.CodexPlus, &p.CodexPro} {
		var updated []M
		for i, model := range *plan {
			if model == nil {
				continue
			}
			id, current := model.CodexEffortFields()
			supported := client.SupportsConfigurationUpdate(id)
			if *current == supported {
				continue
			}
			if updated == nil {
				updated = slices.Clone(*plan)
			}
			next := M(new(*model))
			_, flag := next.CodexEffortFields()
			*flag = supported
			updated[i] = next
		}
		if updated != nil {
			*plan = updated
			changed = true
		}
	}
	return changed
}

// UsesResponsesLite reports whether a client template requests Responses Lite.
func (c CodexClientModels) UsesResponsesLite(slug string) bool {
	return c.responsesLite[strings.ToLower(strings.TrimSpace(slug))]
}

// ThinkingLevels returns a private copy of the template's reasoning levels.
func (c CodexClientModels) ThinkingLevels(slug string) []string {
	return slices.Clone(c.thinkingLevels[strings.ToLower(strings.TrimSpace(slug))])
}

// CodexPersistentTemplate contains the prompts used for Responses SDK conversion.
type CodexPersistentTemplate struct {
	Instructions       string
	BudgetInstructions string
	DeadlineTemplate   string
}

// PersistentTemplate returns the optional Persistent prompts for one slug.
func (c CodexClientModels) PersistentTemplate(slug string) (CodexPersistentTemplate, bool) {
	template, ok := c.persistent[strings.ToLower(strings.TrimSpace(slug))]
	return template, ok
}

// An incomplete optional template disables only this mode, not the whole catalog.
func codexPersistentTemplate(model map[string]any) (CodexPersistentTemplate, bool) {
	messages, _ := model["model_messages"].(map[string]any)
	budget, _ := messages["persistent_turn_budget"].(map[string]any)
	instructions, _ := requiredCodexClientModelString(messages, "persistent_instructions")
	budgetInstructions, _ := requiredCodexClientModelString(budget, "instructions")
	deadline, _ := requiredCodexClientModelString(budget, "deadline_template")
	// The Responses SDK fixes the budget at 24 hours independently of client refresh settings.
	if instructions == "" || budgetInstructions == "" || !strings.Contains(deadline, "{{ deadline }}") {
		return CodexPersistentTemplate{}, false
	}
	return CodexPersistentTemplate{
		Instructions:       instructions,
		BudgetInstructions: budgetInstructions,
		DeadlineTemplate:   deadline,
	}, true
}

func validateCodexClientModel(model map[string]any) ([]string, error) {
	for _, field := range []string{
		"display_name",
		"description",
		"base_instructions",
		"minimal_client_version",
		"visibility",
		"default_reasoning_level",
	} {
		if _, err := requiredCodexClientModelString(model, field); err != nil {
			return nil, err
		}
	}

	contextWindow, err := requiredCodexClientModelInteger(model, "context_window", true)
	if err != nil {
		return nil, err
	}
	maxContextWindow, err := requiredCodexClientModelInteger(model, "max_context_window", true)
	if err != nil {
		return nil, err
	}
	if contextWindow > maxContextWindow {
		return nil, fmt.Errorf("context_window %d exceeds max_context_window %d", contextWindow, maxContextWindow)
	}
	if _, err = requiredCodexClientModelInteger(model, "priority", false); err != nil {
		return nil, err
	}

	levels, ok := model["supported_reasoning_levels"].([]any)
	if !ok || len(levels) == 0 {
		return nil, fmt.Errorf("field %q must be a non-empty array", "supported_reasoning_levels")
	}
	efforts := make([]string, 0, len(levels))
	seen := make(map[string]struct{}, len(levels))
	for i, rawLevel := range levels {
		level, ok := rawLevel.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("field %q entry %d must be an object", "supported_reasoning_levels", i)
		}
		effort, errEffort := requiredCodexClientModelString(level, "effort")
		if errEffort != nil {
			return nil, fmt.Errorf("field %q entry %d: %w", "supported_reasoning_levels", i, errEffort)
		}
		if _, exists := seen[effort]; exists {
			return nil, fmt.Errorf("field %q contains duplicate effort %q", "supported_reasoning_levels", effort)
		}
		seen[effort] = struct{}{}
		efforts = append(efforts, effort)
	}
	defaultLevel, _ := requiredCodexClientModelString(model, "default_reasoning_level")
	if _, exists := seen[defaultLevel]; !exists {
		return nil, fmt.Errorf("default_reasoning_level %q is not listed in supported_reasoning_levels", defaultLevel)
	}
	return efforts, nil
}

func requiredCodexClientModelString(model map[string]any, field string) (string, error) {
	value, ok := model[field].(string)
	value = strings.TrimSpace(value)
	if !ok || value == "" {
		return "", fmt.Errorf("field %q must be a non-empty string", field)
	}
	return value, nil
}

func requiredCodexClientModelInteger(model map[string]any, field string, positive bool) (int64, error) {
	value, ok := model[field].(float64)
	if !ok || math.IsNaN(value) || math.IsInf(value, 0) || math.Trunc(value) != value || value > math.MaxInt64 {
		return 0, fmt.Errorf("field %q must be an integer", field)
	}
	if positive && value <= 0 {
		return 0, fmt.Errorf("field %q must be positive", field)
	}
	if !positive && value < 0 {
		return 0, fmt.Errorf("field %q must not be negative", field)
	}
	return int64(value), nil
}
