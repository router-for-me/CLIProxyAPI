package auth

import (
	"context"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// WithRequestRefreshReadiness marks ctx as an inbound client request that needs
// credential renewal. Platform standby gates may treat that request as evidence
// the host is awake even when no successful upstream round trip is possible.
func WithRequestRefreshReadiness(ctx context.Context) context.Context {
	return coreauth.WithRequestRefreshReadiness(ctx)
}

// HasRequestRefreshReadiness reports whether ctx carries an inbound request refresh marker.
func HasRequestRefreshReadiness(ctx context.Context) bool {
	return coreauth.HasRequestRefreshReadiness(ctx)
}
