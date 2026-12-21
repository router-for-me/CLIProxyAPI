package helps

import "time"

const antigravityAICodeBareDenialTTL = time.Hour

// Only credential-generation keys and expiration times are retained. This
// cache suppresses upstream attempts, never selects a different route.
var antigravityAICodeBareDenials = NewBoundedLRU[string, time.Time](4096)

func RememberAntigravityAICodeBareDenial(key string, now time.Time) {
	if key != "" {
		antigravityAICodeBareDenials.Set(key, now.Round(0).Add(antigravityAICodeBareDenialTTL))
	}
}

func HasAntigravityAICodeBareDenial(key string, now time.Time) bool {
	if key == "" {
		return false
	}
	until, ok := antigravityAICodeBareDenials.Get(key)
	// Do not delete an expired entry here: a concurrent refusal may already
	// have replaced it. The bounded cache will evict unused entries.
	return ok && now.Before(until)
}

// ResetAntigravityAICodeBareDenials resets process-local refusal state for tests.
func ResetAntigravityAICodeBareDenials() {
	antigravityAICodeBareDenials.Purge()
}
