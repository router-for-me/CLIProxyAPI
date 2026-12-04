package helps

import (
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

func codexUltrafastIneligible(auth *cliproxyauth.Auth, tier string) bool {
	return auth != nil && auth.AuthKind() != cliproxyauth.AuthKindAPIKey && !auth.SupportsCodexUltrafast() && strings.EqualFold(strings.TrimSpace(tier), "ultrafast")
}

// NormalizeCodexServiceTierDoc applies the account fallback before payload rules.
func NormalizeCodexServiceTierDoc(doc *ojson.Doc, auth *cliproxyauth.Auth) {
	if doc != nil && codexUltrafastIneligible(auth, doc.Get("service_tier").String()) {
		log.Debug("codex: falling back to priority because the selected OAuth account does not support ultrafast")
		SetStringIfDifferentDoc(doc, "service_tier", "priority")
	}
}

// ValidateCodexServiceTier checks the finalized payload without changing it.
func ValidateCodexServiceTier(body []byte, auth *cliproxyauth.Auth) error {
	if codexUltrafastIneligible(auth, ojson.GetBytesNoCopy(body, "service_tier").String()) {
		return &codexSessionInstructionError{http.StatusBadRequest, "service tier ultrafast is not supported by the selected account"}
	}
	return nil
}
