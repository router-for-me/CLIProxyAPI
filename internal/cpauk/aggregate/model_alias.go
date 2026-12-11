package aggregate

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk/model"
)

// MaxModelAliases bounds the analytics model aliases stored with the price book.
const MaxModelAliases = 500

// ModelAlias records models matching Pattern under Target for analytics. It is
// unrelated to routing aliases: it only changes how CPAUK groups and prices
// usage. Pattern is an exact model ID or a glob where each '*' matches any run
// of characters. An empty Provider applies the alias to every provider.
type ModelAlias struct {
	Provider string `json:"provider,omitempty"`
	Pattern  string `json:"pattern"`
	Target   string `json:"target"`
}

func (a ModelAlias) exact() bool { return !strings.Contains(a.Pattern, "*") }

// Validate checks one alias in isolation; ValidateModelAliases checks the set.
func (a ModelAlias) Validate() error {
	for name, value := range map[string]string{"provider": a.Provider, "pattern": a.Pattern, "target": a.Target} {
		if len(value) > model.MaxStoredStringBytes || !utf8.ValidString(value) || strings.TrimSpace(value) != value {
			return fmt.Errorf("model alias %s must be bounded trimmed text", name)
		}
	}
	if a.Pattern == "" || a.Target == "" {
		return fmt.Errorf("model alias pattern and target are required")
	}
	if strings.Trim(a.Pattern, "*") == "" {
		return fmt.Errorf("model alias pattern %q must contain more than wildcards", a.Pattern)
	}
	if strings.Contains(a.Target, "*") {
		return fmt.Errorf("model alias target %q must be a model ID, not a pattern", a.Target)
	}
	if a.Pattern == a.Target {
		return fmt.Errorf("model alias %q maps a model to itself", a.Pattern)
	}
	return nil
}

// ValidateModelAliases rejects duplicates and chains. Every target must resolve
// to itself, so resolving a model once is final and reprocessing is idempotent.
func ValidateModelAliases(aliases []ModelAlias) error {
	if len(aliases) > MaxModelAliases {
		return fmt.Errorf("model aliases exceed %d entries", MaxModelAliases)
	}
	seen := make(map[string]struct{}, len(aliases))
	for _, alias := range aliases {
		if err := alias.Validate(); err != nil {
			return err
		}
		key := alias.Provider + "\x00" + alias.Pattern
		if _, duplicate := seen[key]; duplicate {
			return fmt.Errorf("duplicate model alias %q", alias.Pattern)
		}
		seen[key] = struct{}{}
	}
	// A global alias applies under every provider, including ones that have
	// their own aliases, so check its target under each of them.
	providers := []string{""}
	for _, alias := range aliases {
		if alias.Provider != "" {
			providers = append(providers, alias.Provider)
		}
	}
	book := PriceBook{ModelAliases: aliases}
	for _, alias := range aliases {
		scopes := providers
		if alias.Provider != "" {
			scopes = []string{alias.Provider}
		}
		for _, provider := range scopes {
			if resolved := book.ResolveModel(provider, alias.Target); resolved != alias.Target {
				return fmt.Errorf("model alias target %q is itself aliased to %q", alias.Target, resolved)
			}
		}
	}
	return nil
}

// ResolveModel returns the analytics model ID for an observed model. Exact
// matches win over patterns and provider-scoped aliases over global ones; the
// first alias in list order wins within a tier. Unmatched models are returned
// unchanged.
func (p PriceBook) ResolveModel(provider, observed string) string {
	for _, exact := range []bool{true, false} {
		for _, providerSpecific := range []bool{true, false} {
			for _, alias := range p.ModelAliases {
				if alias.exact() != exact || (providerSpecific && (alias.Provider == "" || alias.Provider != provider)) || (!providerSpecific && alias.Provider != "") {
					continue
				}
				if (exact && alias.Pattern == observed) || (!exact && matchModelPattern(alias.Pattern, observed)) {
					return alias.Target
				}
			}
		}
	}
	return observed
}

// ApplyModelAlias resolves the event's model from its original observed ID, so
// adding, changing, or removing an alias and reprocessing always converges.
// ModelOriginal is kept only while it differs from the recorded model.
func (p PriceBook) ApplyModelAlias(event model.Event) model.Event {
	original := event.Model
	if event.ModelOriginal != nil {
		original = *event.ModelOriginal
	}
	event.Model = p.ResolveModel(event.Provider, original)
	event.ModelOriginal = nil
	if event.Model != original {
		event.ModelOriginal = &original
	}
	return event
}

// matchModelPattern matches '*' as any run of characters. Unlike path.Match it
// gives '/' no special meaning, because model IDs such as "openai/gpt-oss"
// contain slashes.
func matchModelPattern(pattern, value string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == value
	}
	if !strings.HasPrefix(value, parts[0]) {
		return false
	}
	value = value[len(parts[0]):]
	last := parts[len(parts)-1]
	for _, part := range parts[1 : len(parts)-1] {
		index := strings.Index(value, part)
		if index < 0 {
			return false
		}
		value = value[index+len(part):]
	}
	return len(value) >= len(last) && strings.HasSuffix(value, last)
}
