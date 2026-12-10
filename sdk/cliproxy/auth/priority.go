package auth

import (
	"strconv"
	"strings"
)

// AttributeFilePriority marks priority values inherited from a physical auth file.
const AttributeFilePriority = "file_priority"

// Named priority tiers. Selection always uses the highest available tier, so
// quota-reset pacing and load balancing only compare credentials inside one tier.
const (
	PriorityPreference = 100
	PriorityNormal     = 0
	PriorityReserve    = -100
)

var priorityTierNames = map[string]int{
	"preference": PriorityPreference,
	"preferred":  PriorityPreference,
	"normal":     PriorityNormal,
	"reserve":    PriorityReserve,
}

// ParsePriority accepts an integer priority or a tier name
// ("preference", "normal", "reserve") and returns the numeric priority.
func ParsePriority(value any) (int, bool) {
	switch typed := value.(type) {
	case int:
		return typed, true
	case int64:
		return int(typed), true
	case float64:
		return int(typed), true
	case interface{ Int64() (int64, error) }:
		if i, err := typed.Int64(); err == nil {
			return int(i), true
		}
	case string:
		raw := strings.ToLower(strings.TrimSpace(typed))
		if tier, ok := priorityTierNames[raw]; ok {
			return tier, true
		}
		if i, err := strconv.Atoi(raw); err == nil {
			return i, true
		}
	}
	return 0, false
}

// PriorityTierName returns the tier name for a priority value, or "" when the
// value is a custom number.
func PriorityTierName(priority int) string {
	switch priority {
	case PriorityPreference:
		return "preference"
	case PriorityNormal:
		return "normal"
	case PriorityReserve:
		return "reserve"
	}
	return ""
}

// ApplyAuthPriorityMetadata copies a valid file priority into an auth's metadata and routing attributes.
func ApplyAuthPriorityMetadata(auth *Auth, metadata map[string]any) {
	if auth == nil {
		return
	}
	delete(auth.Attributes, AttributeFilePriority)
	rawPriority, ok := metadata["priority"]
	if !ok {
		return
	}
	parsed, ok := ParsePriority(rawPriority)
	if !ok {
		return
	}
	priority := strconv.Itoa(parsed)
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["priority"] = rawPriority
	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	auth.Attributes["priority"] = priority
	auth.Attributes[AttributeFilePriority] = "true"
}
