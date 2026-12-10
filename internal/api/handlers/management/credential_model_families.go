package management

import (
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// CredentialModelMetadata is optional management-only inventory, keyed by exact registered route ID.
type CredentialModelMetadata struct {
	FamilyID, ThinkingLevel string
	TierRoles               []string
}

// The boolean distinguishes positively observed empty grouping input from a cache miss.
type CredentialModelMetadataReader func(auth *coreauth.Auth, epoch uint64, models []*registry.ModelInfo) (map[string]CredentialModelMetadata, bool)

// SetCredentialModelMetadataReader installs the in-process catalog reader during server construction.
func (h *Handler) SetCredentialModelMetadataReader(reader CredentialModelMetadataReader) {
	h.credentialModelMetadata = reader
}

type credentialFamilyMember struct {
	ID    string `json:"id"`
	Level string `json:"level"`
}

type credentialModelFamily struct {
	ID      string                   `json:"id"`
	Members []credentialFamilyMember `json:"members"`
}

func (h *Handler) addCredentialModelFamilies(response gin.H, credential *coreauth.Auth, epoch uint64, models []*registry.ModelInfo, rows []gin.H) {
	response["model_family_status"] = "unavailable"
	if h.credentialModelMetadata == nil {
		return
	}
	metadata, complete := h.credentialModelMetadata(credential, epoch, models)
	if !complete {
		return
	}
	families := make([]credentialModelFamily, 0)
	familyIndex := make(map[string]int)
	for n, model := range models {
		meta, ok := metadata[model.ID]
		if !ok {
			continue
		}
		row := rows[n]
		if meta.ThinkingLevel != "" {
			row["thinking_level"] = meta.ThinkingLevel
		}
		if len(meta.TierRoles) > 0 {
			row["tier_roles"] = meta.TierRoles
		}
		if id := meta.FamilyID; id != "" {
			row["family_id"] = id
			i, exists := familyIndex[id]
			if !exists {
				i = len(families)
				familyIndex[id] = i
				families = append(families, credentialModelFamily{ID: id})
			}
			families[i].Members = append(families[i].Members, credentialFamilyMember{ID: model.ID, Level: meta.ThinkingLevel})
		}
	}
	response["model_family_status"] = "complete"
	response["model_families"] = families
}
