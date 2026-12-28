package auth

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/json"
	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
	codexauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/credentialweight"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// CredentialFieldPatch contains validated credential changes, without host selectors
// or concurrency settings. Hosts apply it to their current record under their own lock.
type CredentialFieldPatch struct {
	fields   map[string]any
	roots    map[string]struct{}
	excluded []string
}

// HasRoot reports whether this patch explicitly modifies the given top-level field.
func (p *CredentialFieldPatch) HasRoot(root string) bool {
	if p == nil || len(p.roots) == 0 {
		return false
	}
	_, ok := p.roots[root]
	return ok
}

// TouchesCodexOuterCredential reports whether this patch explicitly modifies any
// outer Codex credential, expiration, or refresh-timestamp field.
func (p *CredentialFieldPatch) TouchesCodexOuterCredential() bool {
	return len(p.ExplicitCodexOuterKeys()) > 0
}

// ExplicitCodexOuterKeys returns the set of outer Codex credential, expiration,
// or refresh-timestamp metadata keys explicitly provided by this patch.
func (p *CredentialFieldPatch) ExplicitCodexOuterKeys() map[string]struct{} {
	if p == nil || len(p.roots) == 0 {
		return nil
	}
	var out map[string]struct{}
	for root := range p.roots {
		if codexauth.IsCodexOuterCredentialKey(root) {
			if out == nil {
				out = make(map[string]struct{})
			}
			out[root] = struct{}{}
		}
	}
	return out
}

// ExplicitRefreshTimestampKeys returns the set of canonical last-refresh metadata
// keys explicitly provided by this patch.
func (p *CredentialFieldPatch) ExplicitRefreshTimestampKeys() map[string]struct{} {
	if p == nil || len(p.roots) == 0 {
		return nil
	}
	var out map[string]struct{}
	for _, key := range baseauth.LastRefreshMetadataKeys {
		if _, ok := p.roots[key]; ok {
			if out == nil {
				out = make(map[string]struct{})
			}
			out[key] = struct{}{}
		}
	}
	return out
}

// parseCredentialWeight accepts only JSON integers, including on direct uploads.
// The PATCH handler resolves null as removal before calling this function.
func parseCredentialWeight(raw json.RawMessage) (int64, error) {
	var weight *int64
	if err := json.Unmarshal(raw, &weight); err != nil || weight == nil {
		return 0, fmt.Errorf("weight must be an integer")
	}
	return credentialweight.Normalize(*weight)
}

// ParseCredentialFieldPatch prepares the entire update before any metadata is changed.
func ParseCredentialFieldPatch(fields map[string]json.RawMessage) (*CredentialFieldPatch, error) {
	if len(fields) == 0 {
		return nil, fmt.Errorf("no fields to update")
	}
	normalized, err := normalizeAuthFilePatchFields(fields)
	if err != nil {
		return nil, err
	}
	patch := &CredentialFieldPatch{fields: make(map[string]any, len(normalized)), roots: make(map[string]struct{})}
	for _, path := range slices.Sorted(maps.Keys(normalized)) {
		root, _, nested := strings.Cut(path, ".")
		if nested {
			for i, char := range path {
				if char == '.' {
					if _, conflict := normalized[path[:i]]; conflict {
						return nil, fmt.Errorf("fields %s and %s overlap", path[:i], path)
					}
				}
			}
			switch root {
			case "weight", "request_retry", "excluded_models", "model_aliases", coreauth.AttributeAuthKind:
				return nil, fmt.Errorf("%s does not support nested fields", root)
			}
		}
		raw := normalized[path]
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		var value any
		if !json.Valid(raw) || decoder.Decode(&value) != nil {
			return nil, fmt.Errorf("invalid field %s", path)
		}
		switch path {
		case "weight":
			if value != nil {
				w, errWeight := parseCredentialWeight(raw)
				if errWeight != nil {
					return nil, errWeight
				}
				value = w
			}
		case "request_retry":
			if value != nil {
				number, ok := value.(json.Number)
				n, errNumber := number.Int64()
				if !ok || errNumber != nil || int64(int(n)) != n {
					return nil, fmt.Errorf("request_retry must be an integer or null")
				}
				if n < 0 {
					value = nil
				} else {
					value = int(n)
				}
			}
		case "excluded_models":
			if value != nil {
				models, ok := value.([]any)
				if !ok {
					return nil, fmt.Errorf("excluded_models must be a string array or null")
				}
				for _, m := range models {
					model, valid := m.(string)
					if !valid {
						return nil, fmt.Errorf("excluded_models must be a string array or null")
					}
					patch.excluded = append(patch.excluded, model)
				}
			}
		case "model_aliases":
			if _, errAliases := DecodeOAuthModelAliases(value); errAliases != nil {
				return nil, errAliases
			}
		case coreauth.AttributeAuthKind:
			if value != nil {
				if _, okString := value.(string); !okString {
					return nil, fmt.Errorf("auth_kind must be a string or null")
				}
			}
		}
		patch.fields[path] = value
		patch.roots[root] = struct{}{}
	}
	return patch, nil
}

func normalizeAuthFilePatchFields(fields map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	normalized := make(map[string]json.RawMessage, len(fields))
	seen := make(map[string]bool, len(fields))
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		if strings.TrimSpace(key) == "" {
			return nil, fmt.Errorf("field name is required")
		}
		parts := strings.Split(key, ".")
		for i := range parts {
			parts[i] = strings.TrimSpace(parts[i])
			if parts[i] == "" {
				return nil, fmt.Errorf("invalid field path: %s", key)
			}
		}
		spelling := strings.Join(parts, ".")
		if seen[spelling] {
			return nil, fmt.Errorf("duplicate auth file field %q", spelling)
		}
		seen[spelling] = true
		parts[0] = coreauth.CanonicalCredentialMetadataKey(parts[0])
		path := strings.Join(parts, ".")
		if _, exists := normalized[path]; !exists || path == spelling {
			normalized[path] = fields[key]
		}
	}
	return normalized, nil
}

// DaybreakBlue validates the optional v8 field without changing generic metadata patches.
func (p *CredentialFieldPatch) DaybreakBlue() (*bool, error) {
	if _, present := p.roots["daybreak_blue"]; !present {
		return nil, nil
	}
	enabled, ok := p.fields["daybreak_blue"].(bool)
	if !ok {
		return nil, fmt.Errorf("daybreak_blue must be a boolean")
	}
	return &enabled, nil
}

// Apply updates metadata and the attributes used for dispatch in one operation.
// The host owns persistence, record versioning and notification.
func (p *CredentialFieldPatch) Apply(a *coreauth.Auth) {
	if p == nil || a == nil || len(p.fields) == 0 {
		return
	}
	if a.Metadata == nil {
		a.Metadata = make(map[string]any)
	}
	if a.Attributes == nil {
		a.Attributes = make(map[string]string)
	}
	coreauth.NormalizeCredentialMetadata(a.Metadata)
	wasSIWC := coreauth.IsCodexUseSIWC(a)
	// Nested objects and arrays must not alias a reusable patch.
	fields := coreauth.CloneMetadata(p.fields)
	for path, value := range fields {
		if (path == "weight" || path == "request_retry" || path == coreauth.AttributeAuthKind) && value == nil {
			delete(a.Metadata, path)
			continue
		}
		if path == "headers" && mergeCredentialHeaders(a.Metadata, value) {
			continue
		}
		target := a.Metadata
		for {
			key, rest, nested := strings.Cut(path, ".")
			if !nested {
				target[key] = value
				break
			}
			child, _ := target[key].(map[string]any)
			if child == nil {
				child = make(map[string]any)
				target[key] = child
			}
			target, path = child, rest
		}
	}
	for root := range p.roots {
		switch root {
		case "prefix":
			a.Prefix = credentialPrefix(a.Metadata, a.Attributes[coreauth.AttributePluginOwned] == "true")
		case "proxy_url":
			a.ProxyURL = grantString(a.Metadata, "proxy_url")
		case "headers":
			for key := range a.Attributes {
				if strings.HasPrefix(key, "header:") {
					delete(a.Attributes, key)
				}
			}
			coreauth.ApplyCustomHeadersFromMetadata(a)
		case "priority":
			syncAuthFilePriorityAttribute(a)
		case "weight":
			if w, ok := a.Metadata[root].(int64); ok {
				a.Attributes[root] = strconv.FormatInt(w, 10)
			} else {
				delete(a.Attributes, root)
			}
		case "note", "fingerprint_profile":
			value := grantString(a.Metadata, root)
			if root == "fingerprint_profile" {
				value = strings.ToLower(value)
			}
			if value == "" {
				delete(a.Attributes, root)
			} else {
				a.Attributes[root] = value
			}
		case "disabled":
			if disabled, ok := coreauth.ParseCredentialBool(a.Metadata[root]); ok {
				SetCredentialDisabled(a, disabled)
			}
		case "excluded_models":
			delete(a.Attributes, "excluded_models")
			delete(a.Attributes, "excluded_models_hash")
			ApplyAuthExcludedModelsMeta(a, p.excluded, "")
		}
	}
	_, authKindTouched := p.roots[coreauth.AttributeAuthKind]
	_, useSIWCTouched := p.roots["use_siwc"]
	if useSIWCTouched {
		delete(a.Attributes, "use_siwc")
	}
	if authKindTouched || (useSIWCTouched && strings.EqualFold(strings.TrimSpace(a.Provider), "codex")) {
		syncAuthFileAuthKindAttributeWithState(a, authKindTouched, wasSIWC)
	}
	syncCredentialBoolAttributes(a, a.Metadata, p.roots)
	syncProviderRouting(a, a.Metadata, p.roots)
	SyncOAuthModelAttributes(a, p.roots)
}

const siwcPrevAuthKindAttribute = "siwc_prev_auth_kind"

func syncAuthFileAuthKindAttributeWithState(auth *coreauth.Auth, authKindTouched bool, wasSIWC bool) {
	if auth == nil {
		return
	}
	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	nowSIWC := coreauth.IsCodexUseSIWC(auth)
	if authKindTouched {
		delete(auth.Attributes, siwcPrevAuthKindAttribute)
	} else if wasSIWC == nowSIWC {
		return
	}
	if nowSIWC {
		if !authKindTouched {
			if prevAttr := strings.TrimSpace(auth.Attributes[coreauth.AttributeAuthKind]); prevAttr != "" {
				auth.Attributes[siwcPrevAuthKindAttribute] = prevAttr
				if !strings.EqualFold(prevAttr, coreauth.AuthKindOAuth) {
					if auth.Metadata == nil {
						auth.Metadata = make(map[string]any, 1)
					}
					if existingMeta, _ := auth.Metadata[coreauth.AttributeAuthKind].(string); strings.TrimSpace(existingMeta) == "" {
						auth.Metadata[coreauth.AttributeAuthKind] = prevAttr
					}
				}
			}
		}
		auth.Attributes[coreauth.AttributeAuthKind] = coreauth.AuthKindOAuth
		return
	}
	if !authKindTouched {
		if prev := strings.TrimSpace(auth.Attributes[siwcPrevAuthKindAttribute]); prev != "" {
			delete(auth.Attributes, siwcPrevAuthKindAttribute)
			auth.Attributes[coreauth.AttributeAuthKind] = prev
			return
		}
	}
	if auth.Metadata != nil {
		if raw, ok := auth.Metadata[coreauth.AttributeAuthKind].(string); ok {
			if trimmed := strings.TrimSpace(raw); trimmed != "" {
				switch strings.ToLower(trimmed) {
				case coreauth.AuthKindAPIKey, "api_key", "api-key":
					auth.Attributes[coreauth.AttributeAuthKind] = coreauth.AuthKindAPIKey
				case coreauth.AuthKindOAuth, "oauth2":
					auth.Attributes[coreauth.AttributeAuthKind] = coreauth.AuthKindOAuth
				default:
					auth.Attributes[coreauth.AttributeAuthKind] = trimmed
				}
				return
			}
		}
	}
	if !authKindTouched {
		if prevAttr := strings.TrimSpace(auth.Attributes[coreauth.AttributeAuthKind]); prevAttr != "" && !strings.EqualFold(prevAttr, coreauth.AuthKindOAuth) {
			return
		}
	}
	delete(auth.Attributes, coreauth.AttributeAuthKind)
	if isMetaDCAAuth(auth) {
		auth.Attributes[coreauth.AttributeAuthKind] = coreauth.AuthKindOAuth
		return
	}
	if kind := auth.AuthKind(); kind != "" {
		auth.Attributes[coreauth.AttributeAuthKind] = kind
		return
	}
	auth.Attributes[coreauth.AttributeAuthKind] = coreauth.AuthKindOAuth
}

func isMetaDCAAuth(auth *coreauth.Auth) bool {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "meta") {
		return false
	}
	if auth.Metadata != nil {
		for _, key := range []string{"dca_token", "dcaToken", "api_key", "access_token"} {
			if raw, ok := auth.Metadata[key].(string); ok && strings.HasPrefix(strings.TrimSpace(raw), "dca:") {
				return true
			}
		}
	}
	return false
}

// mergeCredentialHeaders preserves existing keys and treats empty strings as removals.
// Other values keep the generic metadata replacement behavior.
func mergeCredentialHeaders(metadata map[string]any, value any) bool {
	patch, ok := value.(map[string]any)
	if !ok {
		return false
	}
	headers := make(map[string]any)
	for k, v := range coreauth.ExtractCustomHeadersFromMetadata(metadata) {
		headers[k] = v
	}
	for key, raw := range patch {
		v, valid := raw.(string)
		if !valid {
			return false
		}
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		if v = strings.TrimSpace(v); v == "" {
			delete(headers, key)
		} else {
			headers[key] = v
		}
	}
	if len(headers) == 0 {
		delete(metadata, "headers")
	} else {
		metadata["headers"] = headers
	}
	return true
}

// SetCredentialDisabled updates the operator flag without clearing unrelated failures
// when an already enabled credential is patched.
func SetCredentialDisabled(auth *coreauth.Auth, disabled bool) {
	if auth == nil {
		return
	}
	wasDisabled := auth.Disabled || auth.Status == coreauth.StatusDisabled
	auth.Disabled = disabled
	if disabled {
		auth.Status = coreauth.StatusDisabled
		if strings.TrimSpace(auth.StatusMessage) == "" {
			auth.StatusMessage = "disabled via management API"
		}
	} else if wasDisabled {
		auth.Status = coreauth.StatusActive
		auth.StatusMessage = ""
		auth.Unavailable = false
		auth.LastError = nil
	} else if auth.Status == "" {
		auth.Status = coreauth.StatusActive
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["disabled"] = disabled
}

func syncAuthFilePriorityAttribute(auth *coreauth.Auth) {
	if auth == nil {
		return
	}
	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	priority, ok := authFileIntValue(auth.Metadata["priority"])
	if !ok {
		delete(auth.Attributes, "priority")
		delete(auth.Attributes, coreauth.AttributeFilePriority)
		return
	}
	if auth.Attributes[coreauth.AttributeSourceBackend] == coreauth.AuthSourceFile {
		auth.Attributes[coreauth.AttributeFilePriority] = "true"
	}
	if priority == 0 {
		delete(auth.Attributes, "priority")
		return
	}
	auth.Attributes["priority"] = strconv.Itoa(priority)
}

func authFileIntValue(value any) (int, bool) {
	switch typed := value.(type) {
	case int:
		return typed, true
	case int64:
		return int(typed), true
	case float64:
		return int(typed), true
	case json.Number:
		if i, err := typed.Int64(); err == nil {
			return int(i), true
		}
	case string:
		if i, err := strconv.Atoi(strings.TrimSpace(typed)); err == nil {
			return i, true
		}
	}
	return 0, false
}
