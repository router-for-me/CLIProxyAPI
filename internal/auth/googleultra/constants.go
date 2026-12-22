package googleultra

import "time"

const (
	// ProviderID is the top-level provider identifier for Google AI Ultra OAuth.
	ProviderID = "google-ultra"

	// AuthURL is the Google OAuth 2.0 authorization endpoint.
	AuthURL = "https://accounts.google.com/o/oauth2/v2/auth"

	// TokenURL is the Google OAuth 2.0 token endpoint.
	TokenURL = "https://oauth2.googleapis.com/token"

	// RevokeURL is the Google OAuth 2.0 token revocation endpoint.
	RevokeURL = "https://oauth2.googleapis.com/revoke"

	// PlanScope is the required OAuth scope for Google AI Ultra per-user quota access.
	PlanScope = "https://www.googleapis.com/auth/generative-language.peruserquota"

	// DefaultScope is the OAuth scope string requested during Google AI Ultra sign-in.
	DefaultScope = "openid email profile " + PlanScope

	// CallbackPort is the default loopback port for Google AI Ultra OAuth callbacks.
	CallbackPort = 8787

	// CallbackPath is the loopback callback path registered for Google AI Ultra OAuth.
	CallbackPath = "/oauth2callback"

	// SignInTimeout is the maximum time to wait for interactive sign-in completion.
	SignInTimeout = 10 * time.Minute

	// TokenTimeout is the HTTP timeout for credential acquisition and refresh calls.
	TokenTimeout = 30 * time.Second

	// MaxTokenResponseBytes caps OAuth token and revoke response bodies.
	MaxTokenResponseBytes = 256 * 1024

	// SubscriptionType identifies Google AI Ultra plan credentials in metadata.
	SubscriptionType = "google-ai-ultra"

	// DefaultAPIBaseURL is the default Gemini API origin for per-user quota requests.
	DefaultAPIBaseURL = "https://generativelanguage.googleapis.com"

	// DefaultAPIVersion is the Gemini API version for Interactions per-user quota requests.
	DefaultAPIVersion = "v1beta"

	// UsageAPIVersion is the Gemini API version for the per-user quota usage endpoint.
	UsageAPIVersion = "v1alpha"

	// ConfigKeyClientID is the v8 config path for the Google AI Ultra OAuth client ID.
	ConfigKeyClientID = "oauth.providers.google-ultra.client-id"

	// ConfigKeyClientSecret is the v8 config path for the Google AI Ultra OAuth client secret.
	ConfigKeyClientSecret = "oauth.providers.google-ultra.client-secret"

	// ConfigKeyClientVersion is the v8 config path for the Google AI Ultra client attribution version.
	ConfigKeyClientVersion = "oauth.providers.google-ultra.client-version"

	// ConnectionsURL is Google's account connections management page.
	ConnectionsURL = "https://myaccount.google.com/connections"
)
