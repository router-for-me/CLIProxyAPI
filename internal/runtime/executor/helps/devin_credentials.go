package helps

import (
	"strings"

	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// DevinAuthCredentials returns a Devin auth's API key, base URL, and device seed.
func DevinAuthCredentials(auth *cliproxyauth.Auth) (apiKey string, baseURL string, deviceSeed string) {
	if auth == nil {
		return "", DevinDefaultBaseURL, ""
	}
	baseURL = DevinDefaultBaseURL
	if auth.Attributes != nil {
		if v := strings.TrimSpace(auth.Attributes["api_key"]); v != "" {
			apiKey = v
		}
		if v := strings.TrimSpace(auth.Attributes["session_token"]); v != "" && apiKey == "" {
			apiKey = v
		}
		if v := strings.TrimSpace(auth.Attributes["token"]); v != "" && apiKey == "" {
			apiKey = v
		}
		if v := strings.TrimSpace(auth.Attributes["base_url"]); v != "" {
			baseURL = v
		}
		if v := strings.TrimSpace(auth.Attributes["device_seed"]); v != "" {
			deviceSeed = v
		}
	}
	if auth.Metadata != nil {
		if v, ok := auth.Metadata["api_key"].(string); ok && strings.TrimSpace(v) != "" && apiKey == "" {
			apiKey = strings.TrimSpace(v)
		}
		if v, ok := auth.Metadata["session_token"].(string); ok && strings.TrimSpace(v) != "" && apiKey == "" {
			apiKey = strings.TrimSpace(v)
		}
		if v, ok := auth.Metadata["base_url"].(string); ok && strings.TrimSpace(v) != "" && baseURL == DevinDefaultBaseURL {
			baseURL = strings.TrimSpace(v)
		}
		if v, ok := auth.Metadata["device_seed"].(string); ok && strings.TrimSpace(v) != "" && deviceSeed == "" {
			deviceSeed = strings.TrimSpace(v)
		}
	}
	return
}
