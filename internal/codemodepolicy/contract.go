package codemodepolicy

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"unicode/utf8"

	"github.com/MoeForge/moego/json"
	"github.com/google/uuid"
)

// Pinned to the installed Claude Code 2.1.326 Darwin bundle
// (chunk-d73xe1mr.js: bmi, G2, Of, processRemoteEvalPayload) and its local
// control-plane.cjs fetch hook. This is a private client protocol, not a
// documented Anthropic API or a signed account attestation. The path segment
// is the SDK client identifier from G2(), not a credential. The adapter starts
// with a new eval client, so it uses /api/eval, not the gated /api/eval-authed.
const (
	evalPath = "/api/eval/sdk-zAZezfDKGoZuXXKe"
	flag     = "tengu_rustling_blossom"
)

type evalAttributes struct {
	ID                string `json:"id"`
	Account           string `json:"accountUUID"`
	Organization      string `json:"organizationUUID"`
	Platform          string `json:"platform"`
	UserType          string `json:"userType"`
	AppVersion        string `json:"appVersion"`
	SDKCachePartition string `json:"sdkCachePartition"`
}

type evalRequest struct {
	Attributes       evalAttributes `json:"attributes"`
	ForcedVariations struct{}       `json:"forcedVariations"`
	ForcedFeatures   [0]struct{}    `json:"forcedFeatures"`
	URL              string         `json:"url"`
}

func evalPayload(cred Credential) ([]byte, error) {
	nonce, err := uuid.NewRandom()
	if err != nil {
		return nil, errors.New("Code Mode could not create a fresh feature evaluation partition")
	}
	return json.Marshal(evalRequest{Attributes: evalAttributes{
		ID: cred.Account, Account: cred.Account, Organization: cred.Organization,
		Platform: "darwin", UserType: "external", AppVersion: "2.1.326",
		SDKCachePartition: "served-to-bearer:" + nonce.String(),
	}})
}

func matchesProfile(body []byte, cred Credential) bool {
	profile := object(body)
	return stringValue(object(profile["account"])["uuid"]) == cred.Account &&
		stringValue(object(profile["organization"])["uuid"]) == cred.Organization
}

type restriction struct {
	Allowed bool `json:"allowed"`
}

type nativePolicy struct {
	Restrictions     map[string]restriction `json:"restrictions"`
	ComplianceTaints [0]string              `json:"compliance_taints"`
	MonitoringNotice *struct{}              `json:"monitoring_notice"`
	Defaults         map[string]bool        `json:"defaults"`
}

// Keep the narrow subset accepted by control-plane.cjs mergePolicies and the
// native Onr parser. Do not silently drop notices, taints or unknown fields.
func validatePolicy(body []byte) (json.RawMessage, error) {
	invalid := errors.New("Code Mode organization policy has an unsupported schema")
	fields := object(body)
	if !onlyKeys(fields, "restrictions", "compliance_taints", "monitoring_notice", "defaults") {
		return nil, invalid
	}
	var taints []json.RawMessage
	if json.Unmarshal(fields["compliance_taints"], &taints) != nil || taints == nil {
		return nil, invalid
	}
	if len(taints) != 0 || (fields["monitoring_notice"] != nil && string(fields["monitoring_notice"]) != "null") {
		return nil, errors.New("Code Mode organization policy has compliance restrictions or a monitoring notice")
	}
	restrictions, defaults := object(fields["restrictions"]), object(fields["defaults"])
	if restrictions == nil || defaults == nil {
		return nil, invalid
	}
	policy := nativePolicy{Restrictions: make(map[string]restriction, len(restrictions)), Defaults: make(map[string]bool, len(defaults))}
	for key, raw := range restrictions {
		entry := object(raw)
		allowed, ok := boolean(entry["allowed"])
		if !ok || len(entry) != 1 || key == "__proto__" {
			return nil, invalid
		}
		policy.Restrictions[key] = restriction{Allowed: allowed}
	}
	for key, raw := range defaults {
		value, ok := boolean(raw)
		if !ok || key == "__proto__" {
			return nil, invalid
		}
		policy.Defaults[key] = value
	}
	return json.Marshal(policy)
}

func explicitlyEnabled(body []byte) bool {
	payload := object(body)
	if payload["error"] != nil || payload["overrides"] != nil || payload["forcedFeatures"] != nil || payload["forcedVariations"] != nil {
		return false
	}
	if status := payload["status"]; status != nil && string(status) != "200" {
		return false
	}
	entry := object(object(payload["features"])[flag])
	if !onlyKeys(entry, "value", "defaultValue", "source", "on", "off", "ruleId", "experiment", "experimentResult") {
		return false
	}
	if source := entry["source"]; source != nil {
		switch stringValue(source) {
		case "defaultValue", "force", "experiment": // Server evaluation reasons, not local overrides.
		default:
			return false
		}
	}
	if _, valid := boolean(entry["defaultValue"]); entry["defaultValue"] != nil && !valid {
		return false
	}
	if (entry["ruleId"] != nil && entry["ruleId"][0] != '"') ||
		!nullOrObject(entry["experiment"]) || !nullOrObject(entry["experimentResult"]) {
		return false
	}
	if (entry["on"] != nil && string(entry["on"]) != "true") ||
		(entry["off"] != nil && string(entry["off"]) != "false") {
		return false
	}
	// Native bmi can use defaultValue when value is absent. This verifier
	// requires an explicit evaluated boolean, not a feature definition or a
	// default-only entry. No local evaluation, cache, or truthiness coercion.
	return string(entry["value"]) == "true"
}

func nullOrObject(raw json.RawMessage) bool {
	return raw == nil || string(raw) == "null" || object(raw) != nil
}

func object(raw []byte) map[string]json.RawMessage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	return fields
}

func onlyKeys(fields map[string]json.RawMessage, allowed ...string) bool {
	if fields == nil {
		return false
	}
	for key := range fields {
		if !slices.Contains(allowed, key) {
			return false
		}
	}
	return true
}

func stringValue(raw json.RawMessage) string {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return value
}

func boolean(raw json.RawMessage) (value, valid bool) {
	switch string(raw) {
	case "true":
		return true, true
	case "false":
		return false, true
	default:
		return false, false
	}
}

// encoding/json ordinarily accepts duplicate names (last value wins), which
// can make an ambiguous denial look like an allow. Reject duplicates everywhere,
// including escaped aliases, and cap depth before decoding any contract fields.
func strictJSON(data []byte) bool {
	if !utf8.Valid(data) {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if !uniqueValue(decoder, 0) {
		return false
	}
	_, err := decoder.Token()
	return err == io.EOF
}

func uniqueValue(decoder *json.Decoder, depth int) bool {
	if depth >= 64 {
		return false
	}
	token, err := decoder.Token()
	if err != nil {
		return false
	}
	switch token {
	case json.Delim('{'):
		names := make(map[string]struct{})
		for decoder.More() {
			token, err := decoder.Token()
			name, ok := token.(string)
			if err != nil || !ok {
				return false
			}
			if _, duplicate := names[name]; duplicate {
				return false
			}
			names[name] = struct{}{}
			if !uniqueValue(decoder, depth+1) {
				return false
			}
		}
		token, err = decoder.Token()
		return err == nil && token == json.Delim('}')
	case json.Delim('['):
		for decoder.More() {
			if !uniqueValue(decoder, depth+1) {
				return false
			}
		}
		token, err = decoder.Token()
		return err == nil && token == json.Delim(']')
	default:
		_, delimiter := token.(json.Delim)
		return !delimiter
	}
}
