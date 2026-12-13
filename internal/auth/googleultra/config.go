package googleultra

import (
	"errors"
	"fmt"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// ErrNotConfigured indicates that oauth.providers.google-ultra settings are incomplete or missing.
var ErrNotConfigured = errors.New("google-ultra provider is disabled")

// ClientSettings holds the user-configured Google AI Ultra OAuth client parameters and attribution version.
type ClientSettings struct {
	ClientID      string
	ClientSecret  string
	ClientVersion string
}

// ResolveClientSettings validates and extracts required google-ultra settings from cfg.
// All three fields (client-id, client-secret, client-version) must be non-empty.
func ResolveClientSettings(cfg *config.Config) (ClientSettings, error) {
	var settings ClientSettings
	if cfg != nil {
		settings.ClientID = strings.TrimSpace(cfg.GoogleUltra.ClientID)
		settings.ClientSecret = strings.TrimSpace(cfg.GoogleUltra.ClientSecret)
		settings.ClientVersion = strings.TrimSpace(cfg.GoogleUltra.ClientVersion)
	}
	return validateClientSettings(settings)
}

func validateClientSettings(settings ClientSettings) (ClientSettings, error) {
	settings.ClientID = strings.TrimSpace(settings.ClientID)
	settings.ClientSecret = strings.TrimSpace(settings.ClientSecret)
	settings.ClientVersion = strings.TrimSpace(settings.ClientVersion)

	missing := make([]string, 0, 3)
	if settings.ClientID == "" {
		missing = append(missing, ConfigKeyClientID)
	}
	if settings.ClientSecret == "" {
		missing = append(missing, ConfigKeyClientSecret)
	}
	if settings.ClientVersion == "" {
		missing = append(missing, ConfigKeyClientVersion)
	}
	if len(missing) > 0 {
		return ClientSettings{}, fmt.Errorf("%w: configure %s in config.yaml to enable Google AI Ultra", ErrNotConfigured, strings.Join(missing, ", "))
	}
	if !isValidHeaderValue(settings.ClientVersion) {
		return ClientSettings{}, fmt.Errorf("%w: %s contains invalid HTTP header characters", ErrNotConfigured, ConfigKeyClientVersion)
	}
	return settings, nil
}

func isValidHeaderValue(v string) bool {
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

// ResolveExecutionSettings only needs client attribution on a Home node.
// All OAuth exchanges run on the control plane and still require full settings.
func ResolveExecutionSettings(cfg *config.Config) (ClientSettings, error) {
	if cfg == nil || !cfg.Home.Enabled {
		return ResolveClientSettings(cfg)
	}
	version := strings.TrimSpace(cfg.GoogleUltra.ClientVersion)
	if version == "" || !isValidHeaderValue(version) {
		return ClientSettings{}, fmt.Errorf("%w: missing or invalid %s", ErrNotConfigured, ConfigKeyClientVersion)
	}
	return ClientSettings{ClientVersion: version}, nil
}

// IsConfigured reports whether google-ultra has all required OAuth client settings configured.
func IsConfigured(cfg *config.Config) bool {
	_, err := ResolveClientSettings(cfg)
	return err == nil
}
