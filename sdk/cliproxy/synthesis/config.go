// Package synthesis exposes the server's credential generation pipeline to control planes.
package synthesis

import (
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// ConfigCredential ties a generated credential to its normalized input. KeyIndex
// is -1 for native providers and for compatibility groups without nested keys.
type ConfigCredential = synthesizer.ConfigCredential

// ConfigCredentials uses the same provider attributes, metadata and validation
// as the server. Hosts can retain their existing persistent identity scheme.
func ConfigCredentials(cfg *config.Config, now time.Time, ids interface {
	Next(kind string, parts ...string) (string, string)
}) ([]ConfigCredential, error) {
	return synthesizer.NewConfigSynthesizer().ConfigCredentials(&synthesizer.SynthesisContext{
		Config: cfg, Now: now, IDGenerator: ids,
	})
}
