// Package discovery reads the models a provider reports for an OAuth credential
// and builds definitions for the ones the host's catalog does not list. The host
// supplies the credential and catalog, and owns scheduling, storage, and
// registration.
package discovery

import (
	"fmt"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
)

// Model is one model a provider reports for a credential.
type Model struct {
	ID                  string
	DisplayName         string
	Description         string
	Created             int64
	ContextLength       int
	MaxCompletionTokens int
	// ThinkingLevels holds ordered reasoning effort levels, and ThinkingModes
	// the client work modes Codex lists beside them.
	ThinkingLevels  []string
	ThinkingModes   []string
	InputModalities []string
	// Plans names the subscription plans that offer the model. Empty means the
	// provider does not restrict it.
	Plans []string
	// SupportsEffortUpdates reports that the model accepts configuration_update.
	SupportsEffortUpdates bool
}

// ParseClaude reads one page of Anthropic's model list. It returns the ID to
// read the next page after, which is empty on the last page.
func ParseClaude(body []byte) (models []Model, nextID string, err error) {
	list, errList := modelList(body, "data")
	if errList != nil {
		return nil, "", errList
	}
	list.ForEach(func(_, entry ojson.Result) bool {
		id := strings.TrimSpace(entry.Get("id").String())
		if !strings.HasPrefix(strings.ToLower(id), "claude") {
			return true
		}
		model := Model{
			ID:                  id,
			DisplayName:         strings.TrimSpace(entry.Get("display_name").String()),
			ContextLength:       int(entry.Get("max_input_tokens").Int()),
			MaxCompletionTokens: int(entry.Get("max_tokens").Int()),
		}
		if createdAt, errTime := time.Parse(time.RFC3339Nano, strings.TrimSpace(entry.Get("created_at").String())); errTime == nil {
			model.Created = createdAt.Unix()
		}
		models = append(models, model)
		return true
	})
	if ojson.GetBytes(body, "has_more").Bool() {
		nextID = strings.TrimSpace(ojson.GetBytes(body, "last_id").String())
		if nextID == "" {
			return nil, "", fmt.Errorf("model list reports more pages without a last_id")
		}
	}
	return models, nextID, nil
}

// ParseCodex reads the Codex model list.
func ParseCodex(body []byte) ([]Model, error) {
	list, errList := modelList(body, "models")
	if errList != nil {
		return nil, errList
	}
	var models []Model
	list.ForEach(func(_, entry ojson.Result) bool {
		slug := strings.TrimSpace(entry.Get("slug").String())
		if slug == "" {
			return true
		}
		model := Model{
			ID:                    slug,
			DisplayName:           strings.TrimSpace(entry.Get("display_name").String()),
			Description:           strings.TrimSpace(entry.Get("description").String()),
			ContextLength:         int(entry.Get("context_window").Int()),
			InputModalities:       stringList(entry.Get("input_modalities"), ""),
			SupportsEffortUpdates: entry.Get("supports_reasoning_effort_updates").Bool(),
		}
		for _, effort := range stringList(entry.Get("supported_reasoning_levels"), "effort") {
			switch effort {
			case "ultra", "persistent":
				model.ThinkingModes = append(model.ThinkingModes, effort)
			default:
				model.ThinkingLevels = append(model.ThinkingLevels, effort)
			}
		}
		for _, plan := range stringList(entry.Get("available_in_plans"), "") {
			model.Plans = append(model.Plans, strings.ToLower(plan))
		}
		models = append(models, model)
		return true
	})
	return models, nil
}

// modelList returns the model list at path in a provider answer. An answer
// without one is an error, not an empty list, so a host can keep the models it
// found before.
func modelList(body []byte, path string) (ojson.Result, error) {
	list := ojson.GetBytes(body, path)
	if !list.IsArray() {
		return ojson.Result{}, fmt.Errorf("model list response has no %s list", path)
	}
	return list, nil
}

// stringList returns the non-blank strings of a list, or of the named field of
// each of its entries.
func stringList(list ojson.Result, field string) []string {
	var values []string
	list.ForEach(func(_, entry ojson.Result) bool {
		if field != "" {
			entry = entry.Get(field)
		}
		if value := strings.TrimSpace(entry.String()); value != "" {
			values = append(values, value)
		}
		return true
	})
	return values
}
