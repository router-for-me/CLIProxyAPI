package cache

import (
	"crypto/sha256"
	"strings"
)

// Keep the same bounded retention as the original replay fix. Only digests
// are retained, and a miss discards replay metadata while preserving the text.
const claudeWebSearchOwnerLimit = 16384

var claudeWebSearchOwners = NewBoundedLRU[[sha256.Size]byte, struct{}](claudeWebSearchOwnerLimit, nil)

func claudeWebSearchOwnerKey(value, scope string) [sha256.Size]byte {
	return sha256.Sum256([]byte(scope + "\x00" + value))
}

// RecordClaudeWebSearchOwner records a value observed from this credential.
func RecordClaudeWebSearchOwner(value, scope string) {
	if strings.TrimSpace(value) == "" || strings.TrimSpace(scope) == "" {
		return
	}
	claudeWebSearchOwners.GetOrAdd(claudeWebSearchOwnerKey(value, scope), func() struct{} { return struct{}{} })
}

// ClaudeWebSearchOwned reports whether the proxy saw this credential receive the value.
func ClaudeWebSearchOwned(value, scope string) bool {
	_, found := claudeWebSearchOwners.Get(claudeWebSearchOwnerKey(value, scope))
	return found
}
