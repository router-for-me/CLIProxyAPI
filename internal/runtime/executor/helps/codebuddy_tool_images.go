package helps

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

// CodeBuddyModelExcludesImages reports whether the catalog explicitly declares
// a text-only input for this model. The CodeBuddy gateway forwards tool result
// images to vision-capable models unchanged (verified against the live upstream
// on 2026-12-04 for deepseek-v4.1-flash and glm-5.4), so flattening is only
// needed for models whose catalog entry omits the image modality.
//
// An unknown model, or a catalog entry that declares no input modalities, keeps
// the images: dropping them silently removes information the model can read,
// while forwarding them is what the upstream does natively.
func CodeBuddyModelExcludesImages(model string) bool {
	info := registry.LookupModelInfo(model, "codebuddy")
	if info == nil || len(info.SupportedInputModalities) == 0 {
		return false
	}
	for _, modality := range info.SupportedInputModalities {
		if strings.EqualFold(strings.TrimSpace(modality), "image") {
			return false
		}
	}
	return true
}

// NormalizeCodeBuddyToolResults flattens tool message content to text only when
// the target model cannot accept images. Vision-capable models keep the image
// parts so tool results (screenshots, rendered pages) reach the model intact.
func NormalizeCodeBuddyToolResults(payload []byte, model string) []byte {
	if len(payload) == 0 || !CodeBuddyModelExcludesImages(model) {
		return payload
	}
	return NormalizeOpenAIToolResultsTextOnly(payload)
}
