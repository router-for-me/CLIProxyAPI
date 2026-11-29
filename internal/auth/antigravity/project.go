package antigravity

import (
	"errors"
	"strings"

	log "github.com/sirupsen/logrus"
)

// ResolveProjectID decides which project ID to persist after credential login.
//
// Google omits cloudaicompanionProject for some accounts even though the
// Antigravity client itself works for them, because the client falls back to a
// fixed project. Callers that want that behaviour configure a fallback project
// and pass it here; an empty fallback keeps the previous strict behaviour, so
// operators who rely on project discovery failing loudly are unaffected.
//
// Transport, decode, and authorization failures are always returned to the
// caller: those need a real fix, not a silent default.
func ResolveProjectID(email, fetched string, fetchErr error, fallback string) (string, error) {
	if projectID := strings.TrimSpace(fetched); projectID != "" && fetchErr == nil {
		return projectID, nil
	}

	fallback = strings.TrimSpace(fallback)
	if fallback != "" && (fetchErr == nil || errors.Is(fetchErr, ErrProjectIDNotFound)) {
		log.Warnf("antigravity: no project returned by loadCodeAssist for %q, continuing with configured fallback project %s", strings.TrimSpace(email), fallback)
		return fallback, nil
	}

	if fetchErr != nil {
		return "", fetchErr
	}
	return "", ErrProjectIDNotFound
}
