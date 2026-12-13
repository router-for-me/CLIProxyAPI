package registry

import (
	"errors"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"
)

// DevinModelConfig is one model config from Devin's GetCliModelConfigs
// response. Each thinking effort is its own config, e.g. gpt-6-3-astra-high.
type DevinModelConfig struct {
	UID           string
	Label         string
	ContextLength int
	Multimodal    bool
	VendorID      uint64
}

// ParseDevinModelConfigs decodes a GetCliModelConfigs protobuf response.
func ParseDevinModelConfigs(b []byte) ([]DevinModelConfig, error) {
	var results []DevinModelConfig
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil, errors.New("malformed protobuf tag")
		}
		b = b[n:]
		if num == 1 && typ == protowire.BytesType {
			sub, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return nil, errors.New("malformed protobuf submessage")
			}
			b = b[m:]
			if model := parseDevinModelConfig(sub); model.UID != "" {
				results = append(results, model)
			}
			continue
		}
		skip := protowire.ConsumeFieldValue(num, typ, b)
		if skip < 0 {
			return nil, errors.New("failed to skip field")
		}
		b = b[skip:]
	}
	return results, nil
}

func parseDevinModelConfig(b []byte) DevinModelConfig {
	var m DevinModelConfig
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			break
		}
		b = b[n:]
		consumed := -1
		switch {
		case num == 1 && typ == protowire.BytesType: // label
			m.Label, consumed = protowire.ConsumeString(b)
		case num == 5 && typ == protowire.VarintType: // multimodal
			var v uint64
			v, consumed = protowire.ConsumeVarint(b)
			m.Multimodal = v == 1
		case num == 10 && typ == protowire.VarintType: // vendor
			m.VendorID, consumed = protowire.ConsumeVarint(b)
		case num == 18 && typ == protowire.VarintType: // context length
			var v uint64
			v, consumed = protowire.ConsumeVarint(b)
			m.ContextLength = int(v)
		case num == 22 && typ == protowire.BytesType: // chat_model_uid
			m.UID, consumed = protowire.ConsumeString(b)
		}
		if consumed < 0 {
			consumed = protowire.ConsumeFieldValue(num, typ, b)
			if consumed < 0 {
				break
			}
		}
		b = b[consumed:]
	}
	return m
}

// DevinVendorName maps a Devin vendor enum to an owned_by value.
func DevinVendorName(id uint64, uid string) string {
	switch id {
	case 1:
		return "cognition"
	case 2:
		return "openai"
	case 3:
		return "anthropic"
	case 4:
		return "google"
	case 6:
		return "deepseek"
	case 7:
		return "moonshot"
	case 9:
		return "zhipu"
	case 11:
		return "nvidia"
	}
	if strings.Contains(strings.ToLower(uid), "grok") {
		return "xai"
	}
	return "devin"
}

// DevinModelsFromConfigs aggregates per-effort configs into one model per
// base ID, with the efforts as thinking levels, as the static catalog does.
func DevinModelsFromConfigs(configs []DevinModelConfig) ([]*ModelInfo, error) {
	seen := make(map[string]struct{}, len(configs))
	raw := make([]*ModelInfo, 0, len(configs))
	for _, c := range configs {
		id := strings.ToLower(strings.TrimSpace(c.UID))
		if _, dup := seen[id]; dup || id == "" {
			continue
		}
		seen[id] = struct{}{}
		modalities := []string{"text"}
		if c.Multimodal {
			modalities = append(modalities, "image")
		}
		raw = append(raw, &ModelInfo{
			ID:                        id,
			Object:                    "model",
			Type:                      "devin",
			OwnedBy:                   DevinVendorName(c.VendorID, id),
			DisplayName:               c.Label,
			ContextLength:             c.ContextLength,
			MaxCompletionTokens:       64000,
			SupportedInputModalities:  modalities,
			SupportedOutputModalities: []string{"text"},
		})
	}
	if len(raw) == 0 {
		return nil, errors.New("no Devin model configs")
	}
	return sanitizeAndValidateDevinModels(raw)
}

// MergeDevinLiveModels adds live models the static catalog lacks, so the
// executor can resolve their wire UIDs. Static entries keep precedence, and
// models stay known once seen.
func MergeDevinLiveModels(models []*ModelInfo) {
	devinCatalogStore.mu.Lock()
	defer devinCatalogStore.mu.Unlock()
	if devinCatalogStore.live == nil {
		devinCatalogStore.live = make(map[string]*ModelInfo, len(models))
	}
	for _, model := range models {
		if model == nil || model.ID == "" {
			continue
		}
		devinCatalogStore.live[model.ID] = cloneModelInfo(model)
	}
	devinCatalogStore.publishLocked()
}
