// Package pluginapi defines host-side plugin capability schemas and adapters.
package pluginapi

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

// Plugin is the host-side representation produced from a dynamic plugin registration.
type Plugin struct {
	// Metadata identifies the plugin binary and its published source.
	Metadata Metadata
	// Capabilities declares the optional integration points implemented by the plugin.
	Capabilities Capabilities
	// SchemaVersion is the plugin contract version negotiated at registration.
	// Zero means unset (treated as legacy by the host).
	SchemaVersion uint32
}

// Metadata describes a plugin for registry, logging, and diagnostics.
type Metadata struct {
	// Name is the stable human-readable plugin name.
	Name string
	// Version is the plugin release version.
	Version string
	// Author identifies the plugin author or organization.
	Author string
	// GitHubRepository is the repository URL for plugin source and support.
	GitHubRepository string
	// Logo is a plugin-provided display asset reference for management clients.
	Logo string
	// ConfigFields describes plugin-owned configuration fields for management clients.
	ConfigFields []ConfigField
}

// ConfigFieldType classifies plugin-owned configuration values for management clients.
type ConfigFieldType string

const (
	// ConfigFieldTypeString describes a string configuration value.
	ConfigFieldTypeString ConfigFieldType = "string"
	// ConfigFieldTypeNumber describes a numeric configuration value.
	ConfigFieldTypeNumber ConfigFieldType = "number"
	// ConfigFieldTypeInteger describes an integer configuration value.
	ConfigFieldTypeInteger ConfigFieldType = "integer"
	// ConfigFieldTypeBoolean describes a boolean configuration value.
	ConfigFieldTypeBoolean ConfigFieldType = "boolean"
	// ConfigFieldTypeEnum describes a string value constrained to EnumValues.
	ConfigFieldTypeEnum ConfigFieldType = "enum"
	// ConfigFieldTypeArray describes an array configuration value.
	ConfigFieldTypeArray ConfigFieldType = "array"
	// ConfigFieldTypeObject describes an object configuration value.
	ConfigFieldTypeObject ConfigFieldType = "object"
)

// ConfigField describes a plugin-owned configuration field for management clients.
type ConfigField struct {
	// Name is the configuration key under plugins.configs.<pluginID>.
	Name string
	// Type classifies the field value for management clients.
	Type ConfigFieldType
	// Default is the value used when the configuration key is omitted.
	Default any
	// EnumValues lists allowed values when Type is ConfigFieldTypeEnum.
	EnumValues []string
	// Description explains how the plugin uses the field.
	Description string
}

// Capabilities groups the optional host integration interfaces exposed by a plugin.
type Capabilities struct {
	// ModelRegistrar contributes development-time model metadata to the host registry.
	ModelRegistrar ModelRegistrar
	// ModelProvider contributes provider-native static and per-auth model metadata.
	ModelProvider ModelProvider
	// AuthProvider lets the host parse, login, poll, and refresh plugin provider auths.
	AuthProvider AuthProvider
	// AuthProviders lets a plugin register multiple provider auth entries (for example,
	// multi-portal vendors sharing the same plugin). When non-empty, each entry is exposed
	// under its own identifier alongside AuthProvider.
	AuthProviders []AuthProvider
	// FrontendAuthProvider authenticates frontend requests before proxy handling.
	FrontendAuthProvider FrontendAuthProvider
	// FrontendAuthProviderExclusive makes this frontend auth provider the only active request auth provider when selected.
	FrontendAuthProviderExclusive bool
	// FrontendAuthProviderOmitBody opts out of receiving FrontendAuthRequest.Body and
	// FrontendAuthRequest.DecodedBody in FrontendAuthProvider.Authenticate. It is honored
	// only on schema version 7+; the host then skips reading, decoding, and cloning the
	// request body during authentication.
	FrontendAuthProviderOmitBody bool
	// FrontendAuthOmitBody is an alias for FrontendAuthProviderOmitBody.
	FrontendAuthOmitBody bool
	// Scheduler chooses an auth candidate before the built-in scheduler runs.
	Scheduler Scheduler
	// SchedulerAcrossPriorities opts into receiving available candidates across all priority tiers
	// in SchedulerPickRequest.Candidates. When false (default), Candidates only contains
	// credentials from the highest available priority tier.
	SchedulerAcrossPriorities bool
	// SchedulerPickCancel opts into receiving scheduler.pick.cancel push notifications
	// when a request context is canceled while scheduler.pick is in flight (schema v11+).
	SchedulerPickCancel bool
	// SchedulerContinuity optionally evaluates bounded pre-admission continuity when
	// eligible Codex credentials are waiting for quota recovery or after a pre-output 429.
	SchedulerContinuity SchedulerContinuity
	// SessionBindingAdvisor optionally advises native session affinity when creating
	// or replacing a session binding without taking over full scheduling or disabling
	// host.affinity.lookup (schema v14+). It reuses the scheduler.pick RPC transport
	// and receives only eligible candidate IDs, providers, and priorities across tiers.
	SessionBindingAdvisor Scheduler
	// SessionBindingOutcomeObserver optionally receives best-effort terminal outcome
	// notifications for validated recommendations returned by this plugin's
	// SessionBindingAdvisor (schema v15+).
	SessionBindingOutcomeObserver SessionBindingOutcomeObserver
	// SessionBindingRestorer optionally participates in restoring eligible explicit
	// native session bindings after a proxy restart without changing scheduler.pick
	// payloads or disabling host.affinity.lookup (schema v16+).
	SessionBindingRestorer SessionBindingRestorer
	// ModelRouter routes matching requests to a plugin executor, the router's own executor,
	// or a built-in provider before model-to-provider resolution and auth selection.
	ModelRouter ModelRouter
	// Executor sends requests to an upstream provider or local backend.
	Executor ProviderExecutor
	// ExecutorModelScope declares whether Executor serves static models, OAuth auth models, or both.
	// Empty defaults to ExecutorModelScopeOAuth when AuthProvider/AuthProviders is declared,
	// and ExecutorModelScopeBoth otherwise for backward compatibility.
	// When AuthProvider/AuthProviders is declared, only ExecutorModelScopeStatic registers an
	// unauthenticated static model client in ModelRegistry.
	ExecutorModelScope ExecutorModelScope
	// ExecutorAuthProviders lists credential providers whose Home-selected auth can
	// be passed to Executor. An empty list leaves this capability disabled.
	ExecutorAuthProviders []string
	// ExecutorInputFormats lists request protocols accepted directly by Executor. Executors must declare at least one.
	ExecutorInputFormats []string
	// ExecutorOutputFormats lists response protocols emitted directly by Executor. Executors must declare at least one.
	ExecutorOutputFormats []string
	// RequestTranslator converts canonical requests into provider-specific payloads.
	RequestTranslator RequestTranslator
	// RequestNormalizer converts provider-specific requests into canonical payloads.
	RequestNormalizer RequestNormalizer
	// ResponseTranslator converts canonical responses into provider-specific payloads.
	ResponseTranslator ResponseTranslator
	// ResponseBeforeTranslator normalizes upstream responses before native translation.
	ResponseBeforeTranslator ResponseNormalizer
	// ResponseAfterTranslator normalizes translated responses before delivery.
	ResponseAfterTranslator ResponseNormalizer
	// RequestInterceptor rewrites execution requests before and after credential selection.
	RequestInterceptor RequestInterceptor
	// RequestInterceptorOmitBodyBefore opts out of receiving RequestInterceptRequest.Body
	// in InterceptRequestBeforeAuth. It is honored only on schema version 7+; the plugin
	// may still replace the body blindly via RequestInterceptResponse.Body.
	RequestInterceptorOmitBodyBefore bool
	// RequestInterceptorOmitBodyAfter opts out of receiving RequestInterceptRequest.Body
	// in InterceptRequestAfterAuth. It is honored only on schema version 7+; the plugin
	// may still replace the body blindly via RequestInterceptResponse.Body.
	RequestInterceptorOmitBodyAfter bool
	// RequestBodyPatcherBefore scans raw request bodies in the before-auth phase and
	// returns localized byte-range edits via request.patch_body_before (schema v8+).
	RequestBodyPatcherBefore RequestBodyPatcher
	// RequestBodyPatcherAfter scans raw request bodies in the after-auth phase and
	// returns localized byte-range edits via request.patch_body_after (schema v8+).
	RequestBodyPatcherAfter RequestBodyPatcher
	// RequestInterceptorPatchBodyBefore opts into raw request body delivery and byte-range
	// patching in the before-auth phase via request.patch_body_before. It is honored only
	// on schema version 8+.
	RequestInterceptorPatchBodyBefore bool
	// RequestInterceptorPatchBodyAfter opts into raw request body delivery and byte-range
	// patching in the after-auth phase via request.patch_body_after. It is honored only
	// on schema version 8+.
	RequestInterceptorPatchBodyAfter bool
	// RequestLifecyclePlugin asynchronously receives one terminal event for each request that reached request interception.
	RequestLifecyclePlugin RequestLifecyclePlugin
	// ResponseInterceptor rewrites successful non-streaming HTTP responses (execution, count_tokens, and model-directory responses) before downstream delivery.
	ResponseInterceptor ResponseInterceptor
	// ResponseInterceptorOmitRequestBodies opts out of receiving OriginalRequest and
	// RequestBody in ResponseInterceptor.InterceptResponse. It is honored only on
	// schema version 13+; RequestID, Kind, headers, and metadata remain populated.
	ResponseInterceptorOmitRequestBodies bool
	// StreamChunkInterceptor rewrites successful HTTP stream chunks before downstream delivery.
	StreamChunkInterceptor StreamChunkInterceptor
	// StreamChunkOmitRequestBodiesOnHeaderInit opts out of receiving OriginalRequest and
	// RequestBody on StreamChunkHeaderInitIndex calls in StreamChunkInterceptor.InterceptStreamChunk.
	// It is honored only on schema version 13+; RequestID, headers, and metadata remain populated.
	StreamChunkOmitRequestBodiesOnHeaderInit bool
	// WebSocketResponseObserver receives upstream WebSocket response events during execution.
	WebSocketResponseObserver WebSocketResponseObserver
	// CompactionProvider optionally takes over local Responses compaction summary generation,
	// capsule sealing, and replay expansion at executor compaction boundaries.
	CompactionProvider CompactionProvider
	// ThinkingApplier applies validated thinking configuration to provider payloads.
	ThinkingApplier ThinkingApplier
	// UsagePlugin receives completed usage records.
	UsagePlugin UsagePlugin
	// CommandLinePlugin declares and handles plugin-owned command-line flags.
	CommandLinePlugin CommandLinePlugin
	// ManagementAPI declares plugin-owned diagnostic Management API and resource routes.
	ManagementAPI ManagementAPI
	// DataPlaneAPI declares plugin-owned public data-plane routes.
	DataPlaneAPI DataPlaneAPI
	// QuotaProvider surfaces credential quota and billing information for management clients.
	QuotaProvider QuotaProvider
}

// ExecutorModelScope declares which model-registration paths a plugin executor supports.
type ExecutorModelScope string

const (
	// ExecutorModelScopeBoth means the executor supports static and OAuth auth-bound models
	// when no AuthProvider/AuthProviders is declared, or OAuth auth-bound models when credential-bound.
	ExecutorModelScopeBoth ExecutorModelScope = "both"
	// ExecutorModelScopeStatic means the executor supports only non-OAuth static models.
	ExecutorModelScopeStatic ExecutorModelScope = "static"
	// ExecutorModelScopeOAuth means the executor supports only OAuth auth-bound models.
	ExecutorModelScopeOAuth ExecutorModelScope = "oauth"
)

// ModelInfo describes a model contributed by a plugin.
type ModelInfo struct {
	// ID is the stable model identifier used in API requests.
	ID string
	// Object is the API object type, usually "model".
	Object string
	// Created is the Unix timestamp when the model metadata was created.
	Created int64
	// OwnedBy identifies the model owner or provider.
	OwnedBy string
	// Type classifies the model capability family.
	Type string
	// DisplayName is the user-facing model name.
	DisplayName string
	// Name is the provider-native model name.
	Name string
	// Version identifies the model revision when available.
	Version string
	// Description is a short user-facing model summary.
	Description string
	// InputTokenLimit is the maximum accepted input token count.
	InputTokenLimit int64
	// OutputTokenLimit is the maximum generated output token count.
	OutputTokenLimit int64
	// SupportedGenerationMethods lists supported generation method names.
	SupportedGenerationMethods []string
	// ContextLength is the maximum combined context length.
	ContextLength int64
	// MaxCompletionTokens is the maximum completion token count.
	MaxCompletionTokens int64
	// SupportedParameters lists request parameters supported by the model.
	SupportedParameters []string
	// SupportedInputModalities lists accepted input modality names.
	SupportedInputModalities []string
	// SupportedOutputModalities lists produced output modality names.
	SupportedOutputModalities []string
	// Thinking describes optional reasoning controls for the model.
	Thinking *ThinkingSupport
	// UserDefined reports whether the model was provided by user configuration.
	UserDefined bool
	// SupportsDecisions declares that the executor accepts openai-decisions requests for this model.
	SupportsDecisions bool `json:"supports_decisions,omitempty"`
}

// GetSupportsDecisions lets hosts discover the declaration across SDK versions.
func (m ModelInfo) GetSupportsDecisions() bool { return m.SupportsDecisions }

// ThinkingSupport describes supported reasoning budget controls.
type ThinkingSupport struct {
	// Min is the minimum accepted reasoning budget.
	Min int
	// Max is the maximum accepted reasoning budget.
	Max int
	// ZeroAllowed reports whether disabling reasoning is supported.
	ZeroAllowed bool
	// DynamicAllowed reports whether automatic reasoning budget selection is supported.
	DynamicAllowed bool
	// DisableType is the Claude thinking.type that turns thinking off for this
	// model. Empty means "disabled"; claude-sonnet-5-5 needs "between_tools".
	DisableType string
	// Levels lists supported named reasoning levels.
	Levels []string
}

// HostConfigSummary describes host configuration relevant to plugin providers.
type HostConfigSummary struct {
	// AuthDir is the resolved directory containing provider auth material.
	AuthDir string
	// ProxyURL is the configured upstream proxy URL.
	ProxyURL string
	// ForceModelPrefix reports whether model aliases should keep provider prefixes.
	ForceModelPrefix bool
	// OAuthModelAlias maps providers to configured model aliases.
	OAuthModelAlias map[string][]ModelAlias
	// ExcludedModels maps providers to model names hidden by host configuration.
	ExcludedModels map[string][]string
}

// ModelAlias describes one configured provider model alias.
type ModelAlias struct {
	// Name is the provider model name.
	Name string
	// Alias is the host-facing model alias.
	Alias string
}

// AuthData describes a plugin provider auth record exchanged with the host.
type AuthData struct {
	// Provider is the provider key associated with the auth.
	Provider string
	// ID is the stable host auth identifier.
	ID string
	// FileName is the source or persisted auth file name.
	FileName string
	// Label is the user-facing auth label.
	Label string
	// Prefix is the configured model prefix for this auth.
	Prefix string
	// ProxyURL is the auth-specific proxy URL when configured.
	ProxyURL string
	// Disabled reports whether the auth should be skipped.
	Disabled bool
	// StorageJSON contains provider-owned persisted auth data.
	StorageJSON []byte
	// Metadata contains mutable host-managed auth metadata.
	Metadata map[string]any
	// Attributes contains immutable routing and provider attributes.
	Attributes map[string]string
	// NextRefreshAfter is the earliest time the host should refresh this auth.
	NextRefreshAfter time.Time
}

// AuthParseRequest describes auth material offered to a plugin parser.
type AuthParseRequest struct {
	// Provider is the provider key being parsed.
	Provider string
	// Path is the source path of the auth material when available.
	Path string
	// FileName is the auth file name.
	FileName string
	// RawJSON contains the raw auth file payload.
	RawJSON []byte
	// Host contains relevant host configuration.
	Host HostConfigSummary
}

// AuthParseResponse returns the parser decision and parsed auth data.
type AuthParseResponse struct {
	// Handled reports whether the plugin recognized the auth material.
	Handled bool
	// Auth is the parsed auth record when Handled is true.
	Auth AuthData
	// Auths contains multiple parsed auth records when one auth material expands into several runtime auths.
	Auths []AuthData
}

// AuthProvider parses, logs in, polls, and refreshes plugin provider auths.
type AuthProvider interface {
	Identifier() string
	ParseAuth(context.Context, AuthParseRequest) (AuthParseResponse, error)
	StartLogin(context.Context, AuthLoginStartRequest) (AuthLoginStartResponse, error)
	PollLogin(context.Context, AuthLoginPollRequest) (AuthLoginPollResponse, error)
	RefreshAuth(context.Context, AuthRefreshRequest) (AuthRefreshResponse, error)
}

// MultiAuthProvider is an optional extension implemented by an AuthProvider
// that handles multiple provider identifiers (for example, multi-portal vendors).
type MultiAuthProvider interface {
	AuthProvider
	Identifiers() []string
}

// AuthProviderEntry describes user-facing display metadata for one OAuth login entry.
type AuthProviderEntry struct {
	// Identifier is the provider key used for login and callback routing.
	Identifier string `json:"identifier"`
	// Name is the user-facing display label for this entry; falls back to Metadata.Name when empty.
	Name string `json:"name,omitempty"`
	// Logo is the display asset reference for this entry; falls back to Metadata.Logo when empty.
	Logo string `json:"logo,omitempty"`
}

// AuthProviderEntries is an optional extension implemented by an AuthProvider
// that publishes per-entry display metadata (name and logo).
type AuthProviderEntries interface {
	AuthProvider
	AuthEntries() []AuthProviderEntry
}

// AuthLoginStartRequest asks a plugin to start a provider login flow.
type AuthLoginStartRequest struct {
	// Provider is the provider key for the login flow.
	Provider string
	// BaseURL is the host callback or login base URL.
	BaseURL string
	// Host contains relevant host configuration.
	Host HostConfigSummary
	// HTTPClient executes upstream HTTP requests through host transport policy.
	HTTPClient HostHTTPClient `json:"-"`
	// Metadata carries plugin-defined login context.
	Metadata map[string]any
}

// AuthLoginStartResponse returns login flow state for polling.
type AuthLoginStartResponse struct {
	// Provider is the provider key for the login flow.
	Provider string
	// URL is the user-facing login URL.
	URL string
	// State is the opaque plugin login state used for polling.
	State string
	// ExpiresAt is the time when this login flow expires.
	ExpiresAt time.Time
	// Metadata carries plugin-defined polling context.
	Metadata map[string]any
}

// AuthLoginPollRequest asks a plugin to poll a provider login flow.
type AuthLoginPollRequest struct {
	// Provider is the provider key for the login flow.
	Provider string
	// State is the opaque plugin login state returned by StartLogin.
	State string
	// Host contains relevant host configuration.
	Host HostConfigSummary
	// HTTPClient executes upstream HTTP requests through host transport policy.
	HTTPClient HostHTTPClient `json:"-"`
	// Metadata carries plugin-defined polling context.
	Metadata map[string]any
}

// AuthLoginStatus describes the current provider login state.
type AuthLoginStatus string

const (
	// AuthLoginStatusPending means the login flow is still waiting.
	AuthLoginStatusPending AuthLoginStatus = "pending"
	// AuthLoginStatusSuccess means the login flow produced auth data.
	AuthLoginStatusSuccess AuthLoginStatus = "success"
	// AuthLoginStatusError means the login flow failed.
	AuthLoginStatusError AuthLoginStatus = "error"
)

// AuthLoginPollResponse returns the login poll status and auth data.
type AuthLoginPollResponse struct {
	// Status is the current login flow state.
	Status AuthLoginStatus
	// Message contains provider-facing login progress or error text.
	Message string
	// Auth is the completed auth record when Status is success.
	Auth AuthData
	// Auths contains multiple completed auth records when one login flow expands into several runtime auths.
	Auths []AuthData
}

// AuthRefreshRequest asks a plugin to refresh provider auth data.
type AuthRefreshRequest struct {
	// AuthID identifies the auth record to refresh.
	AuthID string
	// AuthProvider identifies the credential provider.
	AuthProvider string
	// StorageJSON contains provider-owned persisted auth data.
	StorageJSON []byte
	// Metadata contains mutable host-managed auth metadata.
	Metadata map[string]any
	// Attributes contains immutable routing and provider attributes.
	Attributes map[string]string
	// Host contains relevant host configuration.
	Host HostConfigSummary
	// HTTPClient executes upstream HTTP requests through host transport policy.
	HTTPClient HostHTTPClient `json:"-"`
}

// AuthRefreshResponse returns refreshed provider auth data.
type AuthRefreshResponse struct {
	// Auth is the refreshed auth record.
	Auth AuthData
	// NextRefreshAfter is the earliest time the host should refresh again.
	NextRefreshAfter time.Time
}

// ModelRegistrar registers plugin-provided models with the host.
// Without an Executor, these models are published only through matching credentials
// after applying their model exclusions.
type ModelRegistrar interface {
	RegisterModels(context.Context, ModelRegistrationRequest) (ModelRegistrationResponse, error)
}

// ModelRegistrationRequest carries host context for model registration.
type ModelRegistrationRequest struct {
	// Plugin is the metadata of the plugin being registered.
	Plugin Metadata
	// MultiProviderModels reports whether the host supports ModelRegistrationResponse.Registrations.
	MultiProviderModels bool `json:"multi_provider_models,omitempty"`
}

// ProviderModels pairs a provider key with the models registered for it.
type ProviderModels struct {
	// Provider is the provider key associated with the returned models.
	Provider string `json:"provider,omitempty"`
	// Models is the complete set of plugin-provided models for Provider.
	Models []ModelInfo `json:"models,omitempty"`
}

// ModelRegistrationResponse returns provider and model metadata to register.
type ModelRegistrationResponse struct {
	// Provider is the provider key associated with the returned models.
	Provider string
	// Models is the complete set of plugin-provided models.
	Models []ModelInfo
	// Registrations registers model sets for multiple providers in one call.
	// When non-empty, each entry is registered under its own Provider for catalog
	// and per-auth model discovery (plugins that also declare an Executor still
	// bind that executor to the first registered provider); when empty, Provider
	// and Models behave as a single registration.
	Registrations []ProviderModels `json:"registrations,omitempty"`
}

// ModelProvider contributes provider-native static and per-auth model metadata.
// StaticModels alone does not make models available without an Executor or matching credentials.
type ModelProvider interface {
	StaticModels(context.Context, StaticModelRequest) (ModelResponse, error)
	ModelsForAuth(context.Context, AuthModelRequest) (ModelResponse, error)
}

// StaticModelRequest carries host context for provider static models.
type StaticModelRequest struct {
	// Plugin is the metadata of the plugin being registered.
	Plugin Metadata
	// Host contains relevant host configuration.
	Host HostConfigSummary
	// MultiProviderModels reports whether the host supports ModelResponse.Registrations.
	MultiProviderModels bool `json:"multi_provider_models,omitempty"`
}

// AuthModelRequest carries auth context for provider model discovery.
type AuthModelRequest struct {
	// Plugin is the metadata of the plugin being registered.
	Plugin Metadata
	// AuthID identifies the auth record used for discovery.
	AuthID string
	// AuthProvider identifies the credential provider.
	AuthProvider string
	// StorageJSON contains provider-owned persisted auth data.
	StorageJSON []byte
	// Metadata contains mutable host-managed auth metadata.
	Metadata map[string]any
	// Attributes contains immutable routing and provider attributes.
	Attributes map[string]string
	// Host contains relevant host configuration.
	Host HostConfigSummary
	// HTTPClient executes upstream HTTP requests through host transport policy.
	HTTPClient HostHTTPClient `json:"-"`
}

// ModelResponse returns provider and model metadata discovered by a plugin.
type ModelResponse struct {
	// Provider is the provider key associated with the returned models.
	Provider string
	// Models is the complete set of discovered provider models.
	Models []ModelInfo
	// Registrations registers static model sets for multiple providers in one call.
	// Used by StaticModels when non-empty; ignored by ModelsForAuth.
	Registrations []ProviderModels `json:"registrations,omitempty"`
	// AuthUpdate contains updated auth data from model discovery when needed.
	AuthUpdate AuthData
}

// FrontendAuthProvider authenticates frontend requests before proxy routing.
type FrontendAuthProvider interface {
	Identifier() string
	Authenticate(context.Context, FrontendAuthRequest) (FrontendAuthResponse, error)
}

// FrontendAuthRequest describes an inbound frontend authentication request.
type FrontendAuthRequest struct {
	// Method is the HTTP method.
	Method string
	// Path is the request path.
	Path string
	// Headers contains inbound request headers.
	Headers http.Header
	// Query contains inbound query parameters.
	Query url.Values
	// Body contains the raw request body as received, before any Content-Encoding decoding.
	Body []byte
	// DecodedBody contains the request body after Content-Encoding decoding. It is set only when
	// the body was content-encoded and the route's handler decodes it, and is nil otherwise.
	DecodedBody []byte
}

// FrontendAuthResponse reports the authentication decision and identity metadata.
type FrontendAuthResponse struct {
	// Authenticated reports whether the request was accepted.
	Authenticated bool
	// Principal is the authenticated subject identifier.
	Principal string
	// Metadata carries plugin-defined identity attributes for downstream use.
	Metadata map[string]string
	// DenyStatusCode optionally specifies an HTTP status code when denying the request.
	DenyStatusCode int
	// DenyMessage optionally specifies an error message when denying the request.
	DenyMessage string
}

const (
	// SchedulerBuiltinRoundRobin delegates auth selection to the built-in round-robin scheduler.
	SchedulerBuiltinRoundRobin = "round-robin"
	// SchedulerBuiltinFillFirst delegates auth selection to the built-in fill-first scheduler.
	SchedulerBuiltinFillFirst = "fill-first"
	// SelectionIDMetadataKey is the metadata key carrying the per-selection identifier in SchedulerOptions.Metadata.
	SelectionIDMetadataKey = "selection_id"
)

const (
	// SessionBindingOutcomeApplied reports that the advisor's recommendation created or replaced the binding.
	SessionBindingOutcomeApplied = "applied"
	// SessionBindingOutcomeSuperseded reports that a concurrent binding took precedence over the advisor's recommendation.
	SessionBindingOutcomeSuperseded = "superseded"
	// SessionBindingOutcomeUnbound reports that selection ended without committing or adopting a binding.
	SessionBindingOutcomeUnbound = "unbound"
)

// SessionBindingOutcomeEvent describes the terminal native session-binding outcome
// for a validated recommendation returned by a SessionBindingAdvisor plugin.
type SessionBindingOutcomeEvent struct {
	// Plugin is the metadata of the plugin being notified.
	Plugin Metadata `json:"plugin,omitempty"`
	// Provider is the normalized provider of the candidate recommended by the advisor.
	Provider string `json:"provider"`
	// Result is one of SessionBindingOutcomeApplied, SessionBindingOutcomeSuperseded,
	// or SessionBindingOutcomeUnbound.
	Result string `json:"result"`
	// SelectionID matches UsageRecord.SelectionID for the same selection when available.
	SelectionID string `json:"selection_id,omitempty"`
}

// SessionBindingOutcomeObserver optionally observes terminal native session-binding
// outcomes for validated recommendations returned by the same plugin's SessionBindingAdvisor.
type SessionBindingOutcomeObserver interface {
	ObserveSessionBindingOutcome(context.Context, SessionBindingOutcomeEvent) error
}

const (
	// SessionBindingRestoreEventCommitted reports a confirmed, committed explicit
	// session binding after a successful request served by the bound credential.
	// One-off fallbacks that preserve an existing binding never emit this event.
	SessionBindingRestoreEventCommitted = "committed"
	// SessionBindingRestoreEventRestored reports that a plugin's restore suggestion
	// was validated and committed into native session affinity by the host.
	SessionBindingRestoreEventRestored = "restored"
)

// SessionBindingRestoreLookupRequest asks an opted-in plugin whether it holds a
// still-valid pre-restart binding hint for an eligible explicit session miss.
// It carries only opaque scoped keys, host affinity timing, and minimal candidate
// metadata without raw session IDs, request bodies, or credential contents.
type SessionBindingRestoreLookupRequest struct {
	// Plugin is the metadata of the plugin being consulted.
	Plugin Metadata `json:"plugin,omitempty"`
	// BindingKey is a stable opaque key scoped to caller, provider, routing model,
	// and explicit session identity.
	BindingKey string `json:"binding_key"`
	// SessionKey is a stable opaque key derived solely from the explicit session
	// identity so explicit session releases can invalidate persisted entries even
	// when the host's in-memory cache is empty.
	SessionKey string `json:"session_key,omitempty"`
	// AliasSessionKeys lists opaque keys derived from verified identity-equivalent
	// aliases (for example verified Antigravity FNV aliases), excluding affinity-only aliases.
	AliasSessionKeys []string `json:"alias_session_keys,omitempty"`
	// Provider is the normalized routing provider for this selection.
	Provider string `json:"provider"`
	// Model is the canonical routing model namespace for this selection.
	Model string `json:"model,omitempty"`
	// AffinityTTL is the host's configured native session-affinity lifetime.
	AffinityTTL time.Duration `json:"affinity_ttl"`
	// HostStartedAt is the timestamp when the current host session-affinity
	// instance started (unchanged across plugin reloads).
	HostStartedAt time.Time `json:"host_started_at,omitempty"`
	// Now is the host's reference timestamp for this lookup.
	Now time.Time `json:"now,omitempty"`
	// Candidates lists currently eligible credentials across priority tiers
	// with minimal metadata (ID, Provider, Priority only).
	Candidates []SchedulerAuthCandidate `json:"candidates,omitempty"`
}

// SessionBindingRestoreLookupResponse returns a persisted pre-restart candidate
// suggestion or abstains when Handled is false.
type SessionBindingRestoreLookupResponse struct {
	// AuthID identifies the suggested credential from Request.Candidates.
	AuthID string `json:"auth_id,omitempty"`
	// Handled reports whether the plugin is suggesting a candidate.
	// False means abstain and continue normal selection.
	Handled bool `json:"handled,omitempty"`
	// LastActiveAt is the timestamp when the pre-restart binding was last active
	// or confirmed. The host enforces that it predates HostStartedAt and has not
	// exceeded AffinityTTL.
	LastActiveAt time.Time `json:"last_active_at,omitempty"`
	// ExpiresAt optionally reports the stored expiration timestamp; when set,
	// the host enforces both LastActiveAt + AffinityTTL and ExpiresAt.
	ExpiresAt time.Time `json:"expires_at,omitempty"`
	// CrossAccount reports whether the persisted binding already experienced a
	// cross-account failover so provider-specific failover limits stay enforced.
	CrossAccount bool `json:"cross_account,omitempty"`
}

// SessionBindingRestoreEvent records a committed explicit session binding or a
// host-confirmed restore for plugins persisting session hints across restarts.
type SessionBindingRestoreEvent struct {
	// Plugin is the metadata of the plugin being notified.
	Plugin Metadata `json:"plugin,omitempty"`
	// Kind is SessionBindingRestoreEventCommitted or SessionBindingRestoreEventRestored.
	Kind string `json:"kind"`
	// BindingKey matches SessionBindingRestoreLookupRequest.BindingKey for the same scope.
	BindingKey string `json:"binding_key"`
	// SessionKey matches SessionBindingRestoreLookupRequest.SessionKey for the same session.
	SessionKey string `json:"session_key"`
	// AliasSessionKeys lists opaque keys for verified identity-equivalent aliases so
	// explicit release by a verified alias can invalidate persisted records even on empty cache.
	// Plugins updating an existing BindingKey record should preserve/union previously stored
	// AliasSessionKeys alongside any keys in the new event.
	AliasSessionKeys []string `json:"alias_session_keys,omitempty"`
	// Provider is the normalized routing provider for this binding.
	Provider string `json:"provider"`
	// Model is the canonical routing model namespace for this binding.
	Model string `json:"model,omitempty"`
	// AuthID is the committed credential ID for this explicit session binding.
	AuthID string `json:"auth_id"`
	// AffinityTTL is the host's configured native session-affinity lifetime.
	AffinityTTL time.Duration `json:"affinity_ttl,omitempty"`
	// ObservedAt is the host timestamp when the binding was confirmed or refreshed.
	ObservedAt time.Time `json:"observed_at,omitempty"`
	// ExpiresAt is the host-computed expiration timestamp for this binding.
	ExpiresAt time.Time `json:"expires_at,omitempty"`
	// HostStartedAt identifies the current host session-affinity startup boundary.
	HostStartedAt time.Time `json:"host_started_at,omitempty"`
	// CrossAccount records whether this binding already experienced a cross-account failover.
	CrossAccount bool `json:"cross_account,omitempty"`
	// Committed reports that this event represents a committed session binding
	// rather than a one-off fallback.
	Committed bool `json:"committed"`
	// Sequence is a strictly monotonic per-host event sequence number ordered with
	// SessionBindingRestoreReleaseEvent.Sequence.
	Sequence uint64 `json:"sequence,omitempty"`
}

// SessionBindingRestoreReleaseEvent informs an opted-in plugin that explicit
// session-affinity invalidation occurred so matching persisted hints must be
// invalidated even when the host's in-memory cache was empty.
type SessionBindingRestoreReleaseEvent struct {
	// Plugin is the metadata of the plugin being notified.
	Plugin Metadata `json:"plugin,omitempty"`
	// SessionKeys lists opaque session keys whose persisted hints must be invalidated.
	SessionKeys []string `json:"session_keys,omitempty"`
	// BindingKeys lists exact scoped opaque binding keys to invalidate without disturbing
	// unrelated caller or provider namespaces.
	BindingKeys []string `json:"binding_keys,omitempty"`
	// AuthID, when non-empty, invalidates persisted hints pointing to this credential.
	AuthID string `json:"auth_id,omitempty"`
	// ExcludeModels lists canonical routing models protected from credential-disable
	// invalidation (for example per-model rebind-on: never entries).
	ExcludeModels []string `json:"exclude_models,omitempty"`
	// ReleasedAt is the host timestamp when the explicit release occurred.
	ReleasedAt time.Time `json:"released_at,omitempty"`
	// Sequence is a strictly monotonic per-host event sequence number ordered with
	// SessionBindingRestoreEvent.Sequence.
	Sequence uint64 `json:"sequence,omitempty"`
}

// SessionBindingRestorer optionally participates in restoring eligible explicit
// native session bindings after a proxy restart (schema v16+).
type SessionBindingRestorer interface {
	LookupSessionBindingRestore(context.Context, SessionBindingRestoreLookupRequest) (SessionBindingRestoreLookupResponse, error)
	ObserveSessionBindingRestore(context.Context, SessionBindingRestoreEvent) error
	ReleaseSessionBindingRestore(context.Context, SessionBindingRestoreReleaseEvent) error
}

// Scheduler chooses an auth candidate before the built-in scheduler runs.
type Scheduler interface {
	Pick(context.Context, SchedulerPickRequest) (SchedulerPickResponse, error)
}

// ModelRouter routes matching requests to a plugin executor, the router's own executor,
// or a built-in provider before model-to-provider resolution and auth selection.
type ModelRouter interface {
	RouteModel(context.Context, ModelRouteRequest) (ModelRouteResponse, error)
}

// SchedulerPickCancelRequest notifies a scheduler plugin that an in-flight
// scheduler.pick request context was canceled or exceeded its deadline.
type SchedulerPickCancelRequest struct {
	// Plugin is the metadata of the plugin being notified.
	Plugin Metadata `json:"plugin,omitempty"`
	// SelectionID matches the selection_id metadata carried on SchedulerPickRequest.
	SelectionID string `json:"selection_id"`
	// Reason describes why the pick context ended ("canceled", "deadline_exceeded", or "done").
	Reason string `json:"reason,omitempty"`
}

// SchedulerPickRequest describes the routing context offered to a scheduler plugin.
type SchedulerPickRequest struct {
	// Plugin is the metadata of the plugin being executed.
	Plugin Metadata
	// Provider is the primary provider key requested by the route.
	Provider string
	// Providers contains every provider key accepted by the route.
	Providers []string
	// Model is the requested model identifier.
	Model string
	// Stream reports whether the request expects streaming output.
	Stream bool
	// Options contains request-scoped scheduler inputs.
	Options SchedulerOptions
	// Candidates contains auth records available for selection.
	Candidates []SchedulerAuthCandidate
}

// SchedulerOptions carries request-scoped scheduler inputs.
type SchedulerOptions struct {
	// Headers contains request headers relevant to scheduling.
	Headers map[string][]string
	// Metadata carries host-provided scheduler context.
	Metadata map[string]any
}

// SchedulerAuthCandidate describes one auth candidate available to a scheduler.
type SchedulerAuthCandidate struct {
	// ID identifies the auth record.
	ID string
	// Provider identifies the auth provider.
	Provider string
	// Priority is the host priority assigned to the auth record.
	Priority int
	// Status is the current host-visible auth status.
	Status string
	// Attributes contains immutable routing and provider attributes.
	Attributes map[string]string
	// Metadata contains mutable host-managed auth metadata.
	Metadata map[string]any
}

// SchedulerPickResponse returns a scheduler plugin routing decision.
type SchedulerPickResponse struct {
	// AuthID identifies the selected auth record.
	AuthID string
	// DelegateBuiltin asks the host to use a named built-in scheduler.
	DelegateBuiltin string
	// Handled reports whether the plugin made a scheduling decision.
	Handled bool
	// Reject indicates that the scheduler explicitly rejected candidate selection.
	// When Reject is true and Handled is true, candidate selection terminates with an error
	// instead of falling back to built-in schedulers.
	Reject bool
	// RejectReason is an optional human-readable reason for why candidate selection was rejected.
	RejectReason string
	// RejectCode is an optional machine-readable error code for the rejection (defaults to "auth_unavailable").
	RejectCode string
	// RejectHTTPStatus optionally sets the HTTP status code (400-599) returned to the client
	// when Reject is true and Handled is true.
	RejectHTTPStatus int
	// RejectRetryAfterSeconds optionally sets a Retry-After delay in seconds when
	// Reject is true and Handled is true.
	RejectRetryAfterSeconds int
	// RejectBody optionally carries a structured JSON object error body when
	// Reject is true and Handled is true.
	RejectBody json.RawMessage
	// ExcludeCandidates optionally lists auth IDs to exclude for the current selection pass
	// when the scheduler declines handling (Handled: false) or delegates to a built-in scheduler.
	ExcludeCandidates []string
}

// UnmarshalJSON supports both Go struct field names and snake_case field names.
func (r *SchedulerPickResponse) UnmarshalJSON(data []byte) error {
	type rawResponse struct {
		AuthID                     *string         `json:"AuthID"`
		AltAuthID                  *string         `json:"auth_id"`
		DelegateBuiltin            *string         `json:"DelegateBuiltin"`
		AltDelegate                *string         `json:"delegate_builtin"`
		Handled                    *bool           `json:"Handled"`
		AltHandled                 *bool           `json:"handled"`
		Reject                     *bool           `json:"Reject"`
		AltReject                  *bool           `json:"reject"`
		RejectReason               *string         `json:"RejectReason"`
		AltRejectReason            *string         `json:"reject_reason"`
		RejectCode                 *string         `json:"RejectCode"`
		AltRejectCode              *string         `json:"reject_code"`
		RejectHTTPStatus           *int            `json:"RejectHTTPStatus"`
		AltRejectHTTPStatus        *int            `json:"reject_http_status"`
		RejectRetryAfterSeconds    *int            `json:"RejectRetryAfterSeconds"`
		AltRejectRetryAfterSeconds *int            `json:"reject_retry_after_seconds"`
		RejectBody                 json.RawMessage `json:"RejectBody"`
		AltRejectBody              json.RawMessage `json:"reject_body"`
		ExcludeCandidates          json.RawMessage `json:"ExcludeCandidates"`
		AltExcludeCandidates       json.RawMessage `json:"exclude_candidates"`
	}
	var raw rawResponse
	if errUnmarshal := json.Unmarshal(data, &raw); errUnmarshal != nil {
		return errUnmarshal
	}
	if raw.AuthID != nil {
		r.AuthID = *raw.AuthID
	} else if raw.AltAuthID != nil {
		r.AuthID = *raw.AltAuthID
	}
	if raw.DelegateBuiltin != nil {
		r.DelegateBuiltin = *raw.DelegateBuiltin
	} else if raw.AltDelegate != nil {
		r.DelegateBuiltin = *raw.AltDelegate
	}
	if raw.Handled != nil {
		r.Handled = *raw.Handled
	} else if raw.AltHandled != nil {
		r.Handled = *raw.AltHandled
	}
	if raw.Reject != nil {
		r.Reject = *raw.Reject
	} else if raw.AltReject != nil {
		r.Reject = *raw.AltReject
	}
	if raw.RejectReason != nil {
		r.RejectReason = *raw.RejectReason
	} else if raw.AltRejectReason != nil {
		r.RejectReason = *raw.AltRejectReason
	}
	if raw.RejectCode != nil {
		r.RejectCode = *raw.RejectCode
	} else if raw.AltRejectCode != nil {
		r.RejectCode = *raw.AltRejectCode
	}
	if raw.RejectHTTPStatus != nil {
		r.RejectHTTPStatus = *raw.RejectHTTPStatus
	} else if raw.AltRejectHTTPStatus != nil {
		r.RejectHTTPStatus = *raw.AltRejectHTTPStatus
	}
	if raw.RejectRetryAfterSeconds != nil {
		r.RejectRetryAfterSeconds = *raw.RejectRetryAfterSeconds
	} else if raw.AltRejectRetryAfterSeconds != nil {
		r.RejectRetryAfterSeconds = *raw.AltRejectRetryAfterSeconds
	}
	if len(raw.RejectBody) > 0 {
		r.RejectBody = normalizeRejectBodyJSON(raw.RejectBody)
	} else if len(raw.AltRejectBody) > 0 {
		r.RejectBody = normalizeRejectBodyJSON(raw.AltRejectBody)
	}
	if len(raw.ExcludeCandidates) > 0 {
		excluded, errExclude := parseExcludeCandidatesJSON(raw.ExcludeCandidates)
		if errExclude != nil {
			return errExclude
		}
		r.ExcludeCandidates = excluded
	} else if len(raw.AltExcludeCandidates) > 0 {
		excluded, errExclude := parseExcludeCandidatesJSON(raw.AltExcludeCandidates)
		if errExclude != nil {
			return errExclude
		}
		r.ExcludeCandidates = excluded
	}
	return nil
}

func normalizeRejectBodyJSON(raw []byte) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !ojson.ValidBytes(trimmed) {
		return nil
	}
	parsed := ojson.ParseBytes(trimmed)
	if !parsed.IsObject() {
		return nil
	}
	var compact bytes.Buffer
	if errCompact := json.Compact(&compact, trimmed); errCompact == nil {
		return json.RawMessage(compact.Bytes())
	}
	return json.RawMessage(bytes.Clone(trimmed))
}

func parseExcludeCandidatesJSON(raw []byte) ([]string, error) {
	if !ojson.ValidBytes(raw) {
		return nil, fmt.Errorf("exclude_candidates contains invalid JSON")
	}
	parsed := ojson.ParseBytes(raw)
	if parsed.Type == ojson.Null {
		return nil, nil
	}
	if !parsed.IsArray() {
		return nil, fmt.Errorf("exclude_candidates must be a JSON array")
	}
	items := parsed.Array()
	out := make([]string, 0, len(items))
	for _, item := range items {
		if item.Type != ojson.String {
			return nil, fmt.Errorf("exclude_candidates entries must be strings")
		}
		out = append(out, item.String())
	}
	return out, nil
}

// SchedulerContinuityDecision selects the host action returned by SchedulerContinuity.
type SchedulerContinuityDecision string

const (
	// SchedulerContinuityReady allows normal admission or redispatch to proceed immediately.
	SchedulerContinuityReady SchedulerContinuityDecision = "ready"
	// SchedulerContinuityWait requests a bounded host-owned pause before re-evaluating candidates.
	SchedulerContinuityWait SchedulerContinuityDecision = "wait"
	// SchedulerContinuityDisabled disables continuity waiting for this request.
	SchedulerContinuityDisabled SchedulerContinuityDecision = "disabled"
)

// SchedulerContinuity evaluates bounded pre-admission and pre-output-429 continuity
// for Codex requests. Implementations must be nonblocking.
type SchedulerContinuity interface {
	Continuity(context.Context, SchedulerContinuityRequest) (SchedulerContinuityResponse, error)
}

// SchedulerContinuityCandidate describes one model/request-eligible auth candidate
// passed to SchedulerContinuity without credential documents.
type SchedulerContinuityCandidate struct {
	// ID identifies the auth record.
	ID string `json:"id"`
	// Provider identifies the auth provider.
	Provider string `json:"provider"`
	// Priority is the host priority assigned to the auth record.
	Priority int `json:"priority,omitempty"`
	// Status is the current host-visible auth status.
	Status string `json:"status,omitempty"`
	// InCooldown reports whether the candidate is currently in quota cooldown for the request.
	InCooldown bool `json:"in_cooldown,omitempty"`
	// CooldownReason describes the quota/cooldown reason when available.
	CooldownReason string `json:"cooldown_reason,omitempty"`
	// CooldownUntil is the host's earliest recorded recovery timestamp when known.
	CooldownUntil *time.Time `json:"cooldown_until,omitempty"`
	// Attributes contains sanitized non-secret routing attributes.
	Attributes map[string]string `json:"attributes,omitempty"`
}

// SchedulerContinuityRequest describes request lifecycle identity and current
// model/request-eligible candidates offered to SchedulerContinuity.
type SchedulerContinuityRequest struct {
	// Plugin is the metadata of the plugin being executed.
	Plugin Metadata `json:"plugin,omitempty"`
	// RequestID uniquely identifies the inbound execution request lifecycle.
	RequestID string `json:"request_id,omitempty"`
	// TraceID identifies the parent inbound request trace when available.
	TraceID string `json:"trace_id,omitempty"`
	// ExecutionSessionID identifies the downstream execution session when present.
	ExecutionSessionID string `json:"execution_session_id,omitempty"`
	// CanonicalSessionID identifies the reconciled canonical session when present.
	CanonicalSessionID string `json:"canonical_session_id,omitempty"`
	// Provider is the primary provider key requested by the route.
	Provider string `json:"provider,omitempty"`
	// Providers lists provider keys accepted by the route.
	Providers []string `json:"providers,omitempty"`
	// Model is the normalized route model identifier.
	Model string `json:"model,omitempty"`
	// RequestedModel is the client-requested model before normalization.
	RequestedModel string `json:"requested_model,omitempty"`
	// Stream reports whether the request expects streaming output.
	Stream bool `json:"stream,omitempty"`
	// Phase identifies the continuity check phase ("pre_admission" or "pre_output_429").
	Phase string `json:"phase,omitempty"`
	// Attempt is the zero-based continuity poll counter within the current gate.
	Attempt int `json:"attempt,omitempty"`
	// ElapsedMs reports elapsed milliseconds since continuity waiting began for this request.
	ElapsedMs int64 `json:"elapsed_ms,omitempty"`
	// Options carries request headers and sanitized metadata.
	Options SchedulerOptions `json:"options,omitempty"`
	// Candidates lists current model/request-eligible candidates without credential documents.
	Candidates []SchedulerContinuityCandidate `json:"candidates,omitempty"`
}

// SchedulerContinuityResponse returns a continuity decision from a scheduler plugin.
type SchedulerContinuityResponse struct {
	// Decision selects "ready", "wait", or "disabled". Empty defaults to "disabled".
	Decision SchedulerContinuityDecision `json:"decision,omitempty"`
	// PollIntervalMs specifies the bounded poll interval in milliseconds when Decision is "wait".
	PollIntervalMs int64 `json:"poll_interval_ms,omitempty"`
	// WaitBudgetMs specifies the request-wide total wait budget in milliseconds when Decision is "wait".
	// Subsequent poll responses may shorten but not extend the first request-wide deadline.
	WaitBudgetMs int64 `json:"wait_budget_ms,omitempty"`
	// Reason is an optional diagnostic explanation.
	Reason string `json:"reason,omitempty"`
}

// UnmarshalJSON supports both Go struct field names and snake_case field names.
func (r *SchedulerContinuityResponse) UnmarshalJSON(data []byte) error {
	type rawResponse struct {
		Decision          *string `json:"Decision"`
		AltDecision       *string `json:"decision"`
		PollIntervalMs    *int64  `json:"PollIntervalMs"`
		AltPollIntervalMs *int64  `json:"poll_interval_ms"`
		WaitBudgetMs      *int64  `json:"WaitBudgetMs"`
		AltWaitBudgetMs   *int64  `json:"wait_budget_ms"`
		Reason            *string `json:"Reason"`
		AltReason         *string `json:"reason"`
	}
	var raw rawResponse
	if errUnmarshal := json.Unmarshal(data, &raw); errUnmarshal != nil {
		return errUnmarshal
	}
	if raw.Decision != nil {
		r.Decision = SchedulerContinuityDecision(*raw.Decision)
	} else if raw.AltDecision != nil {
		r.Decision = SchedulerContinuityDecision(*raw.AltDecision)
	}
	if raw.PollIntervalMs != nil {
		r.PollIntervalMs = *raw.PollIntervalMs
	} else if raw.AltPollIntervalMs != nil {
		r.PollIntervalMs = *raw.AltPollIntervalMs
	}
	if raw.WaitBudgetMs != nil {
		r.WaitBudgetMs = *raw.WaitBudgetMs
	} else if raw.AltWaitBudgetMs != nil {
		r.WaitBudgetMs = *raw.AltWaitBudgetMs
	}
	if raw.Reason != nil {
		r.Reason = *raw.Reason
	} else if raw.AltReason != nil {
		r.Reason = *raw.AltReason
	}
	return nil
}

// ModelRouteRequest describes the original request context offered to a model router plugin.
type ModelRouteRequest struct {
	// Plugin is the metadata of the plugin being executed.
	Plugin Metadata
	// PluginID is the host-local plugin identifier for the router being executed.
	PluginID string
	// SourceFormat is the original client protocol format.
	SourceFormat string
	// RequestedModel is the client-requested model before provider/auth selection.
	RequestedModel string
	// Stream reports whether the request expects streaming output.
	Stream bool
	// Alt carries an alternate route or mode hint when present (for example "responses/compact").
	Alt string
	// Headers contains inbound request headers.
	Headers http.Header
	// Query contains inbound query parameters.
	Query url.Values
	// Body contains the raw client request payload.
	Body []byte
	// Metadata is a best-effort cloned context snapshot. Treat it as read-only and JSON-like.
	Metadata map[string]any
	// AvailableProviders lists built-in provider keys that currently have auth registered.
	// A router may target one of them via TargetKind=provider to run the request through the
	// built-in auth/executor path. Treat as read-only.
	AvailableProviders []string
}

// ModelRouteTargetKind selects the execution target for a handled model route decision.
type ModelRouteTargetKind string

const (
	// ModelRouteTargetSelf routes to the router plugin's own executor.
	ModelRouteTargetSelf ModelRouteTargetKind = "self"
	// ModelRouteTargetExecutor routes to a specific plugin executor.
	ModelRouteTargetExecutor ModelRouteTargetKind = "executor"
	// ModelRouteTargetProvider routes through the built-in auth/executor path.
	ModelRouteTargetProvider ModelRouteTargetKind = "provider"
)

// ModelRouteResponse returns a model router plugin decision.
//
// When Handled is true, set TargetKind to one of self, executor, or provider.
// Target carries the plugin id for executor routes and the provider key for provider routes.
type ModelRouteResponse struct {
	// Handled reports whether the plugin made a routing decision.
	Handled bool
	// TargetKind selects the execution target when Handled is true.
	TargetKind ModelRouteTargetKind
	// Target is the plugin executor id for executor routes and the provider key for provider routes.
	Target string
	// TargetModel is the model name used on the provider path. When empty, the host keeps
	// the original client-requested model. Only meaningful with TargetKind=provider.
	TargetModel string
	// Reason is an optional diagnostic reason for the route decision.
	Reason string
}

// ProviderExecutor handles model execution, streaming, HTTP bridging, and token counting.
type ProviderExecutor interface {
	Identifier() string
	Execute(context.Context, ExecutorRequest) (ExecutorResponse, error)
	ExecuteStream(context.Context, ExecutorRequest) (ExecutorStreamResponse, error)
	CountTokens(context.Context, ExecutorRequest) (ExecutorResponse, error)
	HttpRequest(context.Context, ExecutorHTTPRequest) (ExecutorHTTPResponse, error)
}

// HostHTTPClient executes plugin HTTP requests through host transport policy.
// Plugin executors must use this client for upstream calls so request-log can
// capture the outbound request and raw upstream response when enabled.
type HostHTTPClient interface {
	Do(context.Context, HTTPRequest) (HTTPResponse, error)
	DoStream(context.Context, HTTPRequest) (HTTPStreamResponse, error)
}

// HostModelExecutionRequest describes a model execution request issued through the host.
type HostModelExecutionRequest struct {
	// EntryProtocol is the inbound client protocol format.
	EntryProtocol string `json:"entry_protocol"`
	// ExitProtocol is the target provider protocol format.
	ExitProtocol string `json:"exit_protocol"`
	// Model is the requested model identifier.
	Model string `json:"model"`
	// Stream reports whether the request expects streaming output.
	Stream bool `json:"stream"`
	// Body contains the raw request body.
	Body []byte `json:"body"`
	// Headers contains request headers.
	Headers http.Header `json:"headers"`
	// Query contains request query parameters.
	Query url.Values `json:"query"`
	// Alt carries an alternate route or mode suffix when present.
	Alt string `json:"alt"`
	// ForcedProvider optionally restricts execution to a specific provider.
	ForcedProvider string `json:"forced_provider,omitempty"`
	// AuthID optionally locks execution to an exact credential ID.
	AuthID string `json:"auth_id,omitempty"`
	// ProxyURL optionally overrides the outbound proxy for this model execution only.
	// Supported schemes are http, https, socks5, and socks5h.
	ProxyURL string `json:"proxy_url,omitempty"`
	// Path optionally specifies or overrides the request path (e.g. "/v1/images/generations" or "/v1/images/edits").
	Path string `json:"path,omitempty"`
	// CallerScope optionally carries the opaque caller scope handle from an intercepted
	// request so the host execution resolves the same caller-scoped session and alias state
	// without exposing the downstream client API key.
	CallerScope string `json:"caller_scope,omitempty"`
}

// HostModelExecutionResponse describes a non-streaming host model execution response.
type HostModelExecutionResponse struct {
	// StatusCode is the model execution HTTP status code.
	StatusCode int `json:"status_code"`
	// Headers contains response headers.
	Headers http.Header `json:"headers"`
	// Body contains the raw response body.
	Body []byte `json:"body"`
}

// HostModelStreamResponse describes a streaming host model execution response.
type HostModelStreamResponse struct {
	// StatusCode is the model execution HTTP status code.
	StatusCode int `json:"status_code"`
	// Headers contains response headers.
	Headers http.Header `json:"headers"`
	// StreamID identifies the host-owned stream for later reads.
	StreamID string `json:"stream_id"`
}

// HostModelStreamReadRequest asks the host to read the next model stream chunk.
type HostModelStreamReadRequest struct {
	// StreamID identifies the host-owned stream.
	StreamID string `json:"stream_id"`
}

// HostModelStreamReadResponse returns one model stream chunk or terminal state.
type HostModelStreamReadResponse struct {
	// Payload contains the raw stream chunk bytes.
	Payload []byte `json:"payload"`
	// Error reports a stream error associated with this read.
	Error string `json:"error"`
	// Done reports whether the stream has ended.
	Done bool `json:"done"`
}

// HostModelStreamCloseRequest asks the host to close a model stream.
type HostModelStreamCloseRequest struct {
	// StreamID identifies the host-owned stream.
	StreamID string `json:"stream_id"`
}

// HostModelCatalogRequest asks the host for the currently published model catalog.
type HostModelCatalogRequest struct {
	// Model optionally filters the returned catalog to one model ID (exact match after trimming).
	Model string `json:"model,omitempty"`
	// Provider optionally filters the returned catalog to models available for one provider key.
	Provider string `json:"provider,omitempty"`
}

// HostModelCatalogResponse returns the currently published model definitions and metadata.
type HostModelCatalogResponse struct {
	// Models lists the currently published models in deterministic ID order.
	Models []HostModelCatalogEntry `json:"models"`
}

// HostModelCatalogThinking describes reasoning/thinking controls for a published model.
type HostModelCatalogThinking struct {
	// Min is the minimum accepted reasoning budget.
	Min int `json:"min,omitempty"`
	// Max is the maximum accepted reasoning budget.
	Max int `json:"max,omitempty"`
	// ZeroAllowed reports whether disabling reasoning is supported.
	ZeroAllowed bool `json:"zero_allowed,omitempty"`
	// DynamicAllowed reports whether automatic reasoning budget selection is supported.
	DynamicAllowed bool `json:"dynamic_allowed,omitempty"`
	// DisableType is the provider-specific thinking disable mode when non-default.
	DisableType string `json:"disable_type,omitempty"`
	// Levels lists supported named reasoning levels.
	Levels []string `json:"levels,omitempty"`
	// Modes lists supported client work modes when available.
	Modes []string `json:"modes,omitempty"`
}

// HostModelCatalogEntry describes one published model from the active model catalog.
type HostModelCatalogEntry struct {
	// ID is the published model identifier exposed on /v1/models.
	ID string `json:"id"`
	// Object is the API object type, typically "model".
	Object string `json:"object"`
	// Created is the Unix timestamp when the model metadata was created.
	Created int64 `json:"created,omitempty"`
	// OwnedBy identifies the model owner or organization.
	OwnedBy string `json:"owned_by,omitempty"`
	// Type classifies the model capability family (e.g., "claude", "gemini", "openai").
	Type string `json:"type,omitempty"`
	// DisplayName is the user-facing model display name.
	DisplayName string `json:"display_name,omitempty"`
	// Name is the provider-native model name when present.
	Name string `json:"name,omitempty"`
	// Version identifies the model revision when available.
	Version string `json:"version,omitempty"`
	// Description is a short user-facing model summary.
	Description string `json:"description,omitempty"`
	// InputTokenLimit is the maximum accepted input token count.
	InputTokenLimit int64 `json:"input_token_limit,omitempty"`
	// OutputTokenLimit is the maximum generated output token count.
	OutputTokenLimit int64 `json:"output_token_limit,omitempty"`
	// SupportedGenerationMethods lists supported generation method names.
	SupportedGenerationMethods []string `json:"supported_generation_methods,omitempty"`
	// ContextLength is the maximum combined context length.
	ContextLength int64 `json:"context_length,omitempty"`
	// MaxContextLength is an explicit per-model context window override when configured.
	MaxContextLength int64 `json:"max_context_length,omitempty"`
	// MaxCompletionTokens is the maximum completion token count.
	MaxCompletionTokens int64 `json:"max_completion_tokens,omitempty"`
	// SupportedParameters lists request parameters supported by the model.
	SupportedParameters []string `json:"supported_parameters,omitempty"`
	// SupportedInputModalities lists accepted input modality names.
	SupportedInputModalities []string `json:"supported_input_modalities,omitempty"`
	// SupportedOutputModalities lists produced output modality names.
	SupportedOutputModalities []string `json:"supported_output_modalities,omitempty"`
	// SupportsWebSearch reports whether native web search is supported for this model.
	SupportsWebSearch bool `json:"supports_web_search,omitempty"`
	// SupportsDecisions reports whether the model accepts openai-decisions requests.
	SupportsDecisions bool `json:"supports_decisions,omitempty"`
	// Thinking describes optional reasoning/thinking controls for this model.
	Thinking *HostModelCatalogThinking `json:"thinking,omitempty"`
	// UserDefined reports whether the model came from user configuration.
	UserDefined bool `json:"user_defined,omitempty"`
	// Providers lists the provider keys currently serving this model in availability order.
	Providers []string `json:"providers,omitempty"`
}

type HostRecentRequestEntry struct {
	// Time is the recent request bucket label.
	Time string `json:"time"`
	// Success is the success count in the bucket.
	Success int64 `json:"success"`
	// Failed is the failure count in the bucket.
	Failed int64 `json:"failed"`
}

// HostAuthFileEntry describes one credential exposed through host auth callbacks.
type HostAuthFileEntry struct {
	// ID identifies the credential record.
	ID string `json:"id,omitempty"`
	// AuthIndex is the stable runtime credential index.
	AuthIndex string `json:"auth_index,omitempty"`
	// Name is the credential file name or runtime identifier.
	Name string `json:"name"`
	// Type is the credential provider type.
	Type string `json:"type,omitempty"`
	// Provider is the credential provider key.
	Provider string `json:"provider,omitempty"`
	// Label is the human-readable credential label.
	Label string `json:"label,omitempty"`
	// Status is the current credential status.
	Status string `json:"status,omitempty"`
	// StatusMessage carries the latest status detail.
	StatusMessage string `json:"status_message,omitempty"`
	// Disabled reports whether the credential is disabled.
	Disabled bool `json:"disabled,omitempty"`
	// Unavailable reports whether the credential is currently unavailable.
	Unavailable bool `json:"unavailable,omitempty"`
	// RuntimeOnly reports whether the credential has no backing auth file.
	RuntimeOnly bool `json:"runtime_only,omitempty"`
	// Source reports whether the credential came from file, config, or memory.
	Source string `json:"source,omitempty"`
	// Path is the backing auth file path when available.
	Path string `json:"path,omitempty"`
	// Size is the backing auth file size when available.
	Size int64 `json:"size,omitempty"`
	// ModTime is the last modification time when available.
	ModTime time.Time `json:"modtime,omitempty"`
	// UpdatedAt is the last credential update time.
	UpdatedAt time.Time `json:"updated_at,omitempty"`
	// CreatedAt is the credential creation time.
	CreatedAt time.Time `json:"created_at,omitempty"`
	// LastRefresh is the last refresh timestamp.
	LastRefresh time.Time `json:"last_refresh,omitempty"`
	// NextRetryAfter is the next retry timestamp.
	NextRetryAfter time.Time `json:"next_retry_after,omitempty"`
	// Email is the credential email when available.
	Email string `json:"email,omitempty"`
	// ProjectID is the credential project identifier when available.
	ProjectID string `json:"project_id,omitempty"`
	// AccountType is the credential account type when available.
	AccountType string `json:"account_type,omitempty"`
	// Account is the credential account identifier when available.
	Account string `json:"account,omitempty"`
	// AccountID is the optional operator-configured logical account identifier for configured API keys.
	AccountID string `json:"account_id,omitempty"`
	// Priority is the credential routing priority when available.
	Priority int `json:"priority,omitempty"`
	// Note is the credential note when available.
	Note string `json:"note,omitempty"`
	// BaseURL is the upstream base URL configured for the credential when available.
	BaseURL string `json:"base_url,omitempty"`
	// Websockets reports whether websocket mode is enabled when available.
	Websockets bool `json:"websockets,omitempty"`
	// Success is the recent success count.
	Success int64 `json:"success,omitempty"`
	// Failed is the recent failure count.
	Failed int64 `json:"failed,omitempty"`
	// RecentRequests is the recent request snapshot.
	RecentRequests []HostRecentRequestEntry `json:"recent_requests,omitempty"`
}

// HostAuthGetRequest asks the host for credential JSON by auth index.
type HostAuthGetRequest struct {
	// AuthIndex identifies the credential index.
	AuthIndex string `json:"auth_index"`
}

// HostAuthGetResponse returns credential JSON resolved by auth index.
type HostAuthGetResponse struct {
	// AuthIndex identifies the credential index.
	AuthIndex string `json:"auth_index"`
	// Name is the credential file name or runtime identifier.
	Name string `json:"name,omitempty"`
	// Path is the backing auth file path when available.
	Path string `json:"path,omitempty"`
	// JSON contains the credential JSON payload.
	JSON json.RawMessage `json:"json"`
}

// HostAuthGetRuntimeResponse returns runtime credential information by auth index.
type HostAuthGetRuntimeResponse struct {
	// Auth is the runtime credential entry.
	Auth HostAuthFileEntry `json:"auth"`
}

// HostAuthSaveRequest asks the host to persist credential JSON to a physical auth file.
type HostAuthSaveRequest struct {
	// Name is the target auth file name. It must end with .json.
	Name string `json:"name"`
	// JSON contains the credential JSON payload to save.
	JSON json.RawMessage `json:"json"`
}

// HostAuthSaveResponse reports the saved physical auth file.
type HostAuthSaveResponse struct {
	// Name is the saved auth file name.
	Name string `json:"name"`
	// Path is the saved auth file path.
	Path string `json:"path"`
}

// HostAuthModelsRequest asks the host for the models registered for one or all credentials.
type HostAuthModelsRequest struct {
	// AuthIndex identifies the credential index; empty requests all credentials.
	AuthIndex string `json:"auth_index,omitempty"`
}

// HostAuthModelsResponse returns the models registered for each matching credential.
type HostAuthModelsResponse struct {
	// Credentials lists the credentials and their registered models.
	Credentials []HostAuthModels `json:"credentials"`
}

// HostAuthModels describes the models registered for one credential.
type HostAuthModels struct {
	// ID identifies the credential record.
	ID string `json:"id"`
	// AuthIndex is the stable runtime credential index.
	AuthIndex string `json:"auth_index"`
	// Provider is the credential provider key.
	Provider string `json:"provider"`
	// Models lists the model identifiers registered for this credential in the global registry.
	Models []string `json:"models"`
}

// Host affinity lookup status outcomes.
const (
	HostAffinityStatusBound       = "bound"
	HostAffinityStatusUnbound     = "unbound"
	HostAffinityStatusAmbiguous   = "ambiguous"
	HostAffinityStatusUnsupported = "unsupported"
)

// HostAffinityLookupRequest asks the host to observe the current affinity binding for a session.
type HostAffinityLookupRequest struct {
	// Provider identifies the model provider (e.g., "anthropic", "openai").
	Provider string `json:"provider"`
	// Model identifies the requested model.
	Model string `json:"model"`
	// SessionID identifies the client session.
	SessionID string `json:"session_id"`
}

// HostAffinityLookupResponse describes the observed affinity binding state for a session.
type HostAffinityLookupResponse struct {
	// Status reports the observation outcome ("bound", "unbound", "ambiguous", "unsupported").
	Status string `json:"status"`
	// AuthIndex identifies the bound credential index usable with host.auth.get_runtime when Status is "bound".
	AuthIndex string `json:"auth_index,omitempty"`
	// ObservedAt reports the observation timestamp.
	ObservedAt time.Time `json:"observed_at,omitempty"`
	// Disabled reports whether the bound credential is known to be disabled.
	Disabled bool `json:"disabled,omitempty"`
	// Unavailable reports whether the bound credential is currently unavailable.
	Unavailable bool `json:"unavailable,omitempty"`
}

// HostContextDoneRequest asks the host whether the request context bound to host_callback_id is done.
type HostContextDoneRequest struct {
	// HostCallbackID identifies the active host callback context supplied on the plugin RPC request.
	HostCallbackID string `json:"host_callback_id"`
}

// HostContextDoneResponse reports whether the host callback context is done.
type HostContextDoneResponse struct {
	// Done reports whether the bound context has been canceled, timed out, or closed.
	Done bool `json:"done"`
	// Reason classifies why the context ended ("canceled", "deadline_exceeded", "closed", or "done").
	Reason string `json:"reason,omitempty"`
	// Error carries the underlying context error text when Done is true.
	Error string `json:"error,omitempty"`
}

// HostContextWaitRequest asks the host to wait until the request context bound to host_callback_id is done or timeout_ms elapses.
type HostContextWaitRequest struct {
	// HostCallbackID identifies the active host callback context supplied on the plugin RPC request.
	HostCallbackID string `json:"host_callback_id"`
	// TimeoutMS bounds the wait in milliseconds. Zero waits until the context or callback scope ends.
	TimeoutMS int64 `json:"timeout_ms,omitempty"`
}

// HostContextWaitResponse reports the outcome of waiting on a host callback context.
type HostContextWaitResponse struct {
	// Done reports whether the bound context has been canceled, timed out, or closed.
	Done bool `json:"done"`
	// TimedOut reports whether timeout_ms elapsed while the context was still active.
	TimedOut bool `json:"timed_out,omitempty"`
	// Reason classifies why the context ended ("canceled", "deadline_exceeded", "closed", or "done").
	Reason string `json:"reason,omitempty"`
	// Error carries the underlying context error text when Done is true.
	Error string `json:"error,omitempty"`
}

// HostRoutingResetCooldownRequest asks the host to clear quota and cooldown routing state for one credential.
type HostRoutingResetCooldownRequest struct {
	// AuthIndex identifies the credential index.
	AuthIndex string `json:"auth_index"`
}

// HostRoutingResetCooldownResponse reports the credential whose quota and cooldown state was cleared.
type HostRoutingResetCooldownResponse struct {
	// AuthIndex identifies the credential index.
	AuthIndex string `json:"auth_index"`
	// Models lists the model keys whose routing state was reset.
	Models []string `json:"models,omitempty"`
}

// HTTPWireProfile configures transport-level wire representation for plugin HTTP requests.
type HTTPWireProfile struct {
	// HTTP1Only forces the transport to use HTTP/1.1 and disables HTTP/2 negotiation.
	HTTP1Only bool `json:"http1_only,omitempty"`
	// DisableAutoCompression prevents transparent decompression and automatic Accept-Encoding injection.
	DisableAutoCompression bool `json:"disable_auto_compression,omitempty"`
	// HeaderProfile defines desired header-name order and exact casing on the wire.
	HeaderProfile []string `json:"header_profile,omitempty"`
}

// HTTPRequest describes an upstream HTTP request issued through the host.
type HTTPRequest struct {
	// Method is the HTTP method.
	Method string
	// URL is the absolute upstream URL.
	URL string
	// Headers contains request headers.
	Headers http.Header
	// Body contains the raw request body.
	Body []byte
	// WireProfile specifies optional outbound HTTP wire profile settings.
	WireProfile *HTTPWireProfile `json:"wire_profile,omitempty"`
}

// HTTPResponse describes a non-streaming host HTTP response.
type HTTPResponse struct {
	// StatusCode is the upstream HTTP status code.
	StatusCode int
	// Headers contains upstream response headers.
	Headers http.Header
	// Body contains the raw response body.
	Body []byte
}

// HTTPStreamResponse describes a streaming host HTTP response.
type HTTPStreamResponse struct {
	// StatusCode is the upstream HTTP status code.
	StatusCode int
	// Headers contains upstream response headers.
	Headers http.Header
	// Chunks yields streaming payload chunks until the channel closes.
	Chunks <-chan HTTPStreamChunk
}

// HTTPStreamChunk carries one host HTTP stream chunk or an error.
type HTTPStreamChunk struct {
	// Payload contains the raw stream chunk bytes.
	Payload []byte
	// Err reports a stream error associated with this chunk.
	Err error
}

// ExecutorHTTPRequest describes an executor-owned HTTP request.
type ExecutorHTTPRequest struct {
	// AuthID identifies the selected credential.
	AuthID string
	// AuthProvider identifies the credential provider.
	AuthProvider string
	// Method is the HTTP method.
	Method string
	// URL is the absolute upstream URL.
	URL string
	// Headers contains request headers.
	Headers http.Header
	// Body contains the raw request body.
	Body []byte
	// StorageJSON contains provider-owned auth storage for this concrete auth.
	StorageJSON []byte
	// Metadata contains mutable host-managed auth metadata.
	Metadata map[string]any
	// Attributes contains immutable routing and provider attributes.
	Attributes map[string]string
	// HTTPClient executes upstream HTTP requests through host transport policy and request-log capture.
	HTTPClient HostHTTPClient `json:"-"`
}

// ExecutorHTTPResponse describes an executor-owned HTTP response.
type ExecutorHTTPResponse struct {
	// StatusCode is the upstream HTTP status code.
	StatusCode int
	// Headers contains upstream response headers.
	Headers http.Header
	// Body contains the raw response body.
	Body []byte
}

// ExecutorRequest describes a model execution or token counting call.
type ExecutorRequest struct {
	// AuthID identifies the selected credential.
	AuthID string
	// AuthProvider identifies the credential provider.
	AuthProvider string
	// Model is the requested model identifier.
	Model string
	// Format is the target request or response protocol format.
	Format string
	// Stream reports whether the request expects streaming output.
	Stream bool
	// Alt carries an alternate route or mode suffix when present.
	Alt string
	// Headers contains request headers passed to the executor.
	Headers http.Header
	// Query contains request query parameters passed to the executor.
	Query url.Values
	// OriginalRequest contains the raw client request body.
	OriginalRequest []byte
	// SourceFormat is the original client protocol format.
	SourceFormat string
	// Payload contains the translated provider payload.
	Payload []byte
	// Metadata is an extension bag for host and plugin coordination data.
	Metadata map[string]any
	// StorageJSON contains provider-owned auth storage for this concrete auth.
	StorageJSON []byte
	// AuthMetadata contains mutable host-managed auth metadata.
	AuthMetadata map[string]any
	// AuthAttributes contains immutable routing and provider attributes.
	AuthAttributes map[string]string
	// HTTPClient executes upstream HTTP requests through host transport policy and request-log capture.
	HTTPClient HostHTTPClient `json:"-"`
}

// UsageAttribution reports optional upstream credential identity
// resolved by a plugin executor when no built-in credential was selected upfront.
type UsageAttribution struct {
	// AuthIndex identifies the selected credential index.
	AuthIndex string `json:"auth_index,omitempty"`
	// AuthType identifies the selected credential type (e.g. "oauth", "api_key").
	AuthType string `json:"auth_type,omitempty"`
	// Source identifies the upstream account, project, or credential label.
	Source string `json:"source,omitempty"`
}

// UsageMeasurement reports an optional upstream-metered usage value
// emitted by a plugin executor alongside standard token accounting.
type UsageMeasurement struct {
	// Name identifies the measurement (for example, "credits" or "workbuddy:credits").
	// The host canonically namespaces measurements as "<pluginID>:<metric>".
	Name string `json:"name"`
	// Value is the finite numeric measurement value. A pointer preserves fractional
	// values and distinguishes an explicit zero from a missing value.
	Value *float64 `json:"value"`
	// Unit optionally describes the measurement unit (for example, "credits", "requests", "seconds").
	Unit string `json:"unit,omitempty"`
}

// Clone returns a deep copy of UsageMeasurement.
func (m UsageMeasurement) Clone() UsageMeasurement {
	var valPtr *float64
	if m.Value != nil {
		v := *m.Value
		valPtr = &v
	}
	return UsageMeasurement{
		Name:  m.Name,
		Value: valPtr,
		Unit:  m.Unit,
	}
}

// CloneUsageMeasurements returns a deep copy of a slice of UsageMeasurement values.
func CloneUsageMeasurements(items []UsageMeasurement) []UsageMeasurement {
	if len(items) == 0 {
		return nil
	}
	out := make([]UsageMeasurement, len(items))
	for i := range items {
		out[i] = items[i].Clone()
	}
	return out
}

// UsageMeasurementsPtr returns a pointer to a cloned non-empty UsageMeasurement slice, or nil when empty.
func UsageMeasurementsPtr(items []UsageMeasurement) *[]UsageMeasurement {
	cloned := CloneUsageMeasurements(items)
	if len(cloned) == 0 {
		return nil
	}
	return &cloned
}

// ExecutorResponse returns a non-streaming executor result.
type ExecutorResponse struct {
	// Payload contains the raw response body.
	Payload []byte
	// Headers contains response headers to forward or inspect.
	Headers http.Header
	// Metadata is an extension bag for executor-specific response data.
	Metadata map[string]any
	// Attribution reports optional upstream credential identity for usage tracking.
	Attribution *UsageAttribution `json:"attribution,omitempty"`
	// UsageMeasurements reports optional upstream-metered usage values for this execution.
	UsageMeasurements []UsageMeasurement `json:"usage_measurements,omitempty"`
}

// ExecutorStreamResponse returns a streaming executor result.
type ExecutorStreamResponse struct {
	// Headers contains response headers available before stream chunks.
	Headers http.Header
	// Chunks yields streaming payload chunks until the channel closes.
	Chunks <-chan ExecutorStreamChunk
	// Attribution reports optional upstream credential identity for usage tracking.
	Attribution *UsageAttribution `json:"attribution,omitempty"`
	// UsageMeasurements reports optional upstream-metered usage values known when the stream starts.
	UsageMeasurements []UsageMeasurement `json:"usage_measurements,omitempty"`
}

// ExecutorStreamChunk carries one streaming payload chunk or an error.
type ExecutorStreamChunk struct {
	// Payload contains the raw stream chunk bytes.
	Payload []byte
	// Err reports a stream error associated with this chunk.
	Err error
	// UsageMeasurements reports optional upstream-metered usage values observed with this chunk
	// (including measurements known only at the end of a stream).
	UsageMeasurements []UsageMeasurement `json:"usage_measurements,omitempty"`
}

// RequestTranslator converts canonical request payloads to another format.
type RequestTranslator interface {
	TranslateRequest(context.Context, RequestTransformRequest) (PayloadResponse, error)
}

// RequestNormalizer converts request payloads into a canonical format.
type RequestNormalizer interface {
	NormalizeRequest(context.Context, RequestTransformRequest) (PayloadResponse, error)
}

// ResponseTranslator converts canonical response payloads to another format.
type ResponseTranslator interface {
	TranslateResponse(context.Context, ResponseTransformRequest) (PayloadResponse, error)
}

// ResponseNormalizer converts response payloads into a canonical format.
type ResponseNormalizer interface {
	NormalizeResponse(context.Context, ResponseTransformRequest) (PayloadResponse, error)
}

// RequestInterceptor rewrites execution requests before and after credential selection.
type RequestInterceptor interface {
	InterceptRequestBeforeAuth(context.Context, RequestInterceptRequest) (RequestInterceptResponse, error)
	InterceptRequestAfterAuth(context.Context, RequestInterceptRequest) (RequestInterceptResponse, error)
}

// RequestLifecyclePlugin receives asynchronous terminal events after execution finishes, fails, is rejected, or is canceled.
type RequestLifecyclePlugin interface {
	HandleRequestComplete(context.Context, RequestCompletion) error
}

// ResponseInterceptor rewrites successful non-streaming responses (execution, count_tokens, and model-directory responses) before downstream delivery.
type ResponseInterceptor interface {
	InterceptResponse(context.Context, ResponseInterceptRequest) (ResponseInterceptResponse, error)
}

// StreamChunkInterceptor rewrites successful stream chunks before downstream delivery.
type StreamChunkInterceptor interface {
	InterceptStreamChunk(context.Context, StreamChunkInterceptRequest) (StreamChunkInterceptResponse, error)
}

// WebSocketResponseObserver observes upstream WebSocket response events received during execution.
type WebSocketResponseObserver interface {
	ObserveWebSocketResponseEvent(context.Context, WebSocketResponseEvent) error
}

// StreamChunkHeaderInitIndex marks the header-only stream initialization interceptor call.
const StreamChunkHeaderInitIndex = -1

// CallerScopeMetadataKey is the metadata key carrying the opaque downstream caller scope handle.
const CallerScopeMetadataKey = "caller_scope"

// RequestTransformRequest describes a request payload transformation.
type RequestTransformRequest struct {
	// FromFormat is the source protocol format.
	FromFormat string
	// ToFormat is the target protocol format.
	ToFormat string
	// Model is the requested model identifier.
	Model string
	// Stream reports whether the request expects streaming output.
	Stream bool
	// Body contains the payload to transform.
	Body []byte
}

// ResponseTransformRequest describes a response payload transformation.
type ResponseTransformRequest struct {
	// FromFormat is the source protocol format.
	FromFormat string
	// ToFormat is the target protocol format.
	ToFormat string
	// Model is the requested model identifier.
	Model string
	// Stream reports whether the response is streaming.
	Stream bool
	// OriginalRequest contains the raw client request body.
	OriginalRequest []byte
	// TranslatedRequest contains the provider request body.
	TranslatedRequest []byte
	// Body contains the response payload to transform.
	Body []byte
}

// RequestInterceptRequest describes a request about to be executed upstream.
type RequestInterceptRequest struct {
	// RequestID uniquely identifies one model execution and correlates it with RequestCompletion.
	RequestID string
	// TraceID identifies the parent inbound HTTP request when available.
	TraceID string
	// SourceFormat is the original client protocol format.
	SourceFormat string
	// ToFormat is the selected upstream protocol format. It is empty before credential selection.
	ToFormat string
	// Model is the current execution model. After credential selection this is the selected upstream model.
	Model string
	// RequestedModel is the client-requested model before alias/model-pool rewriting.
	RequestedModel string
	// Stream reports whether the request expects streaming output.
	Stream bool
	// Headers contains the current upstream request headers.
	Headers http.Header
	// Body contains the current request payload. Treat it as read-only; modifications must be returned in RequestInterceptResponse.Body.
	Body []byte
	// CallerScope carries an opaque, irreversible handle identifying the downstream caller
	// when available (mirrors Metadata[CallerScopeMetadataKey]).
	CallerScope string
	// Metadata is a best-effort cloned context snapshot. Treat it as read-only and JSON-like.
	Metadata map[string]any
}

// RequestInterceptResponse returns request modifications.
type RequestInterceptResponse struct {
	// Path optionally overrides the target request path (e.g. "/v1/images/generations").
	Path string `json:"path,omitempty"`
	// Headers replaces matching current request headers and preserves headers not mentioned here.
	Headers http.Header
	// Body replaces the current request body only when non-empty.
	Body []byte
	// BodyEdits applies localized byte-range replacements to the current request body when Body is empty.
	BodyEdits []RequestBodyEdit `json:"body_edits,omitempty"`
	// Edits is an alias for BodyEdits.
	Edits []RequestBodyEdit `json:"edits,omitempty"`
	// ClearHeaders explicitly removes current request headers before Headers is applied.
	ClearHeaders []string
	// Terminate stops the interceptor chain and prevents the request from reaching an upstream executor.
	Terminate bool
	// TerminateScope narrows Terminate for after-auth interceptors. Empty or
	// "request" keeps request-final behavior. "credential" means the selected
	// credential is unusable for this request only: no cooldown, no failure
	// counting, no usage record, and selection continues with the next
	// candidate. If no candidate is left, the interceptor's response is returned.
	// Unknown values behave as "request". Before-auth interceptors ignore it.
	TerminateScope string
	// StatusCode is the downstream HTTP status used when Terminate is true. Invalid values default to 403.
	StatusCode int
	// ResponseHeaders contains downstream response headers used when Terminate is true.
	ResponseHeaders http.Header
	// ResponseBody contains the downstream response body used when Terminate is true.
	ResponseBody []byte
}

// RequestBodyPatcher scans a raw request body and returns localized byte-range edits
// without JSON/Base64 request body wrapping.
type RequestBodyPatcher interface {
	PatchRequestBody(context.Context, []byte) (RequestBodyPatchResponse, error)
}

// RequestBodyEdit describes a 0-based [Start:End] byte-range replacement in a UTF-8 JSON request body.
type RequestBodyEdit struct {
	// Start is the inclusive 0-based start byte offset in the input body.
	Start int `json:"start"`
	// End is the exclusive 0-based end byte offset in the input body.
	End int `json:"end"`
	// Replacement is the UTF-8 replacement text spliced into [Start:End].
	Replacement string `json:"replacement,omitempty"`
	// ReplacementBytes optionally carries raw replacement bytes when non-empty.
	ReplacementBytes []byte `json:"replacement_bytes,omitempty"`
}

// RequestBodyPatchResponse returns localized byte-range edits for a request body.
type RequestBodyPatchResponse struct {
	// Edits lists byte-range replacements relative to the input body received by this plugin.
	// When empty, the host reuses the input body without copying.
	Edits []RequestBodyEdit `json:"edits,omitempty"`
}

// RequestCompletionOutcome identifies how an intercepted request ended.
type RequestCompletionOutcome string

const (
	// RequestCompletionSucceeded means the request completed successfully.
	RequestCompletionSucceeded RequestCompletionOutcome = "succeeded"
	// RequestCompletionFailed means model execution failed.
	RequestCompletionFailed RequestCompletionOutcome = "failed"
	// RequestCompletionRejected means a request interceptor terminated the request before execution.
	RequestCompletionRejected RequestCompletionOutcome = "rejected"
	// RequestCompletionCanceled means the request context was canceled or the downstream client disconnected.
	RequestCompletionCanceled RequestCompletionOutcome = "canceled"
)

// RequestCompletion describes the terminal state of an intercepted request.
type RequestCompletion struct {
	RequestID      string
	TraceID        string
	SourceFormat   string
	Model          string
	RequestedModel string
	Stream         bool
	Outcome        RequestCompletionOutcome
	StatusCode     int
	Error          string
	StartedAt      time.Time
	CompletedAt    time.Time
	Metadata       map[string]any
}

// ResponseInterceptRequest.Kind values identifying the intercepted response category.
const (
	// ResponseInterceptKindModelList identifies model-directory and model-detail catalog responses.
	ResponseInterceptKindModelList = "model_list"
	// ResponseInterceptKindExecution identifies non-streaming model execution responses.
	ResponseInterceptKindExecution = "execution"
	// ResponseInterceptKindCountTokens identifies non-streaming token-counting responses.
	ResponseInterceptKindCountTokens = "count_tokens"
)

// ResponseInterceptRequest describes a successful non-streaming response.
type ResponseInterceptRequest struct {
	// Kind identifies the response being intercepted ("model_list", "execution", or "count_tokens").
	// Empty means unknown (older hosts); plugins must then fall back to their own detection.
	// Kept as the first struct field without a JSON tag so plugins can read it from the leading
	// bytes of the RPC frame without decoding a large response body.
	Kind            string
	RequestID       string
	SourceFormat    string
	Model           string
	RequestedModel  string
	Stream          bool
	RequestHeaders  http.Header
	ResponseHeaders http.Header
	// OriginalRequest contains the raw client request body, or nil on model-list responses
	// or when the plugin opts out via response_interceptor_omit_request_bodies on schema v13+.
	OriginalRequest []byte
	// RequestBody contains the provider/executed request payload, or nil on model-list responses
	// or when the plugin opts out via response_interceptor_omit_request_bodies on schema v13+.
	RequestBody []byte
	Body        []byte
	StatusCode  int
	// Metadata is a best-effort cloned context snapshot. Treat it as read-only, JSON-like,
	// and an open map: plugins must ignore keys they do not recognize, and the host may add
	// keys in any release without a schema bump.
	Metadata map[string]any
}

// ResponseInterceptResponse returns non-streaming response modifications.
type ResponseInterceptResponse struct {
	// Headers replaces matching current response headers and preserves headers not mentioned here.
	Headers http.Header
	// Body replaces the current response body only when non-empty.
	Body []byte
	// ClearHeaders explicitly removes current response headers before Headers is applied.
	ClearHeaders []string
}

// StreamChunkInterceptRequest describes a successful stream chunk before downstream delivery.
type StreamChunkInterceptRequest struct {
	RequestID       string
	SourceFormat    string
	Model           string
	RequestedModel  string
	RequestHeaders  http.Header
	ResponseHeaders http.Header
	// OriginalRequest contains the raw client request body.
	// On header-init (ChunkIndex == StreamChunkHeaderInitIndex):
	//   - schema_version >= 13 with stream_chunk_omit_request_bodies_on_header_init: omitted (nil)
	//   - otherwise: populated as a fresh clone
	// On payload chunks (ChunkIndex >= 0):
	//   - schema_version >= 3: omitted (nil); cache from header-init or request intercept hooks
	//   - schema_version < 3: populated as a fresh clone each call (legacy compatibility)
	// Callers must treat this slice as read-only; hosts clone before delivery to keep snapshots isolated.
	OriginalRequest []byte
	// RequestBody contains the provider/executed request payload.
	// Same population / cloning / schema-version rules as OriginalRequest.
	RequestBody []byte
	Body        []byte
	// HistoryChunks contains a bounded recent history of chunks already delivered downstream.
	// The host currently retains at most 64 chunks and 1 MiB total history bytes.
	// Always preserved on header-init (ChunkIndex == StreamChunkHeaderInitIndex) when non-empty.
	// On payload chunks (ChunkIndex >= 0):
	//   - schema_version >= 5: omitted (nil) to avoid per-chunk cloning and serialization
	//   - schema_version < 5: populated as a fresh clone each call (legacy compatibility)
	// Callers must treat these slices as read-only; hosts clone before delivery to keep snapshots isolated.
	HistoryChunks [][]byte
	// ChunkIndex starts at 0 for payload chunks. StreamChunkHeaderInitIndex marks the header-only initialization call.
	ChunkIndex int
	// Metadata is a best-effort cloned context snapshot. Treat it as read-only and JSON-like.
	Metadata map[string]any
}

// StreamChunkInterceptResponse returns stream chunk modifications.
type StreamChunkInterceptResponse struct {
	// Headers replaces matching current stream headers and preserves headers not mentioned here.
	Headers http.Header
	// Body replaces the current stream chunk body only when non-empty.
	Body []byte
	// ClearHeaders explicitly removes current stream headers before Headers is applied.
	ClearHeaders []string
	// DropChunk skips delivery of the current payload chunk and prevents it from entering HistoryChunks.
	// Header updates returned with DropChunk still apply to the interceptor chain state.
	DropChunk bool
}

// WebSocketResponseEvent describes an upstream WebSocket response event received during execution.
type WebSocketResponseEvent struct {
	RequestID      string
	TraceID        string
	SourceFormat   string
	Model          string
	RequestedModel string
	Provider       string
	AuthID         string
	AuthLabel      string
	AuthType       string
	AccountID      string
	EventType      string
	Payload        []byte
	Metadata       map[string]any
}

// PayloadResponse returns a transformed raw payload.
type PayloadResponse struct {
	// Body contains the transformed payload bytes.
	Body []byte
}

// ThinkingConfig is the public canonical thinking configuration passed to plugins.
type ThinkingConfig struct {
	// Mode is the canonical thinking mode: budget, level, none, or auto.
	Mode string
	// Budget is the normalized thinking token budget.
	Budget int
	// Level is the normalized named thinking effort level.
	Level string
}

// ThinkingApplyRequest asks a plugin to apply canonical thinking config.
type ThinkingApplyRequest struct {
	// Provider is the normalized provider key being applied.
	Provider string
	// Model describes the model associated with the request.
	Model ModelInfo
	// Config is the already parsed and normalized thinking config.
	Config ThinkingConfig
	// Body contains the provider payload to rewrite.
	Body []byte
}

// ThinkingApplier applies provider-specific thinking configuration.
type ThinkingApplier interface {
	// Identifier returns the provider key handled by this thinking applier.
	Identifier() string
	// ApplyThinking returns the payload with provider-specific thinking fields.
	ApplyThinking(context.Context, ThinkingApplyRequest) (PayloadResponse, error)
}

// UsagePlugin receives usage records after request completion.
type UsagePlugin interface {
	HandleUsage(context.Context, UsageRecord)
}

// CommandLinePlugin declares and handles plugin-owned command-line flags.
type CommandLinePlugin interface {
	RegisterCommandLine(context.Context, CommandLineRegistrationRequest) (CommandLineRegistrationResponse, error)
	ExecuteCommandLine(context.Context, CommandLineExecutionRequest) (CommandLineExecutionResponse, error)
}

// CommandLineRegistrationRequest carries host context for command-line registration.
type CommandLineRegistrationRequest struct {
	// Plugin is the metadata of the plugin being registered.
	Plugin Metadata
}

// CommandLineRegistrationResponse lists command-line flags owned by a plugin.
type CommandLineRegistrationResponse struct {
	// Flags contains the concrete flags to expose in -help.
	Flags []CommandLineFlag
}

// CommandLineFlag describes one plugin-owned command-line flag.
type CommandLineFlag struct {
	// Name is the flag name without leading dashes.
	Name string
	// Usage is shown in -help output.
	Usage string
	// Type is one of bool, string, int, int64, float64, or duration.
	Type string
	// DefaultValue is parsed according to Type before flag registration.
	DefaultValue string
}

// CommandLineFlagValue describes a parsed command-line flag value.
type CommandLineFlagValue struct {
	// Name is the flag name without leading dashes.
	Name string
	// Type is one of bool, string, int, int64, float64, or duration.
	Type string
	// Value is the parsed value in string form.
	Value string
	// Set reports whether the user explicitly provided this flag.
	Set bool
}

// CommandLineExecutionRequest describes a plugin command-line invocation.
type CommandLineExecutionRequest struct {
	// Plugin is the metadata of the plugin being executed.
	Plugin Metadata
	// Program is os.Args[0].
	Program string
	// Args contains every command-line argument after Program, including all flags.
	Args []string
	// ConfigPath is the effective configuration path used by the host.
	ConfigPath string
	// Host contains relevant host configuration.
	Host HostConfigSummary
	// Flags contains all currently registered command-line flags visible to the host.
	Flags map[string]CommandLineFlagValue
	// TriggeredFlags contains the plugin-owned flags that triggered this execution.
	TriggeredFlags map[string]CommandLineFlagValue
}

// CommandLineExecutionResponse returns command-line output from a plugin.
type CommandLineExecutionResponse struct {
	// Stdout is written to process stdout after plugin execution.
	Stdout []byte
	// Stderr is written to process stderr after plugin execution.
	Stderr []byte
	// Auths contains auth records created by the command. The host persists them.
	Auths []AuthData
	// ExitCode is used as the process exit code when non-zero.
	ExitCode int
}

// ManagementAPI declares plugin-owned Management API and resource routes.
type ManagementAPI interface {
	RegisterManagement(context.Context, ManagementRegistrationRequest) (ManagementRegistrationResponse, error)
}

// ManagementRegistrationRequest carries host context for Management API registration.
type ManagementRegistrationRequest struct {
	// Plugin is the metadata of the plugin being registered.
	Plugin Metadata
	// BasePath is the only Management API prefix plugins may register under.
	BasePath string
	// ResourceBasePath is the plugin resource prefix for browser-navigable resources.
	ResourceBasePath string
}

// ManagementRegistrationResponse lists plugin-owned Management API and resource routes.
type ManagementRegistrationResponse struct {
	// Routes contains the exact Management API routes to expose.
	Routes []ManagementRoute
	// Resources contains browser-navigable plugin resources exposed under /v0/resource/plugins/<pluginID>/.
	Resources []ResourceRoute
}

// ManagementRoute describes one plugin-owned Management API route.
type ManagementRoute struct {
	// Method is the HTTP method, for example GET or POST.
	Method string
	// Path is an exact path under /v0/management/. Relative paths are resolved under that prefix.
	Path string
	// Menu is a legacy resource menu label. GET routes with Menu are registered under /v0/resource/plugins/<pluginID>/.
	Menu string
	// Description explains the legacy resource menu entry for UI display.
	Description string
	// Handler processes matching Management API requests.
	Handler ManagementHandler
}

// ResourceRoute describes one plugin-owned browser-navigable resource route.
type ResourceRoute struct {
	// Path is an exact path under /v0/resource/plugins/<pluginID>/. Relative paths are resolved under that prefix.
	Path string
	// Menu is the management UI menu label for this GET resource.
	Menu string
	// Description explains the resource route for UI display.
	Description string
	// Handler processes matching resource requests. Resource requests are not management-authenticated.
	Handler ManagementHandler
}

// ManagementHandler handles one plugin-owned Management API or resource route.
type ManagementHandler interface {
	HandleManagement(context.Context, ManagementRequest) (ManagementResponse, error)
}

// ManagementRequest describes an authenticated Management API request.
type ManagementRequest struct {
	// Method is the HTTP method.
	Method string
	// Path is the request path.
	Path string
	// Headers contains request headers.
	Headers http.Header
	// Query contains request query parameters.
	Query url.Values
	// Body contains the raw request body.
	Body []byte
}

// ManagementResponse describes a plugin Management API response.
type ManagementResponse struct {
	// StatusCode is the HTTP status code. Zero defaults to 200.
	StatusCode int
	// Headers contains response headers.
	Headers http.Header
	// Body contains the raw response body.
	// On schema_version >= 6, JSON bodies are returned without HTML entity escaping.
	// On schema_version < 6, JSON response string values are HTML-escaped for legacy compatibility.
	Body []byte
}

// DataPlaneAPI declares plugin-owned public data-plane routes.
type DataPlaneAPI interface {
	RegisterDataPlane(context.Context, DataPlaneRegistrationRequest) (DataPlaneRegistrationResponse, error)
}

// DataPlaneRegistrationRequest carries host context for public data-plane registration.
type DataPlaneRegistrationRequest struct {
	// Plugin is the metadata of the plugin being registered.
	Plugin Metadata
	// BasePath is the conventional public data-plane prefix. It is informational:
	// routes may use any absolute path except the reserved management namespaces.
	BasePath string
}

// DataPlaneRegistrationResponse lists plugin-owned public data-plane routes.
type DataPlaneRegistrationResponse struct {
	// Routes contains the exact data-plane routes to expose.
	Routes []DataPlaneRoute
}

// DataPlaneRoute describes one plugin-owned public data-plane route.
type DataPlaneRoute struct {
	// Method is the HTTP method, for example GET or POST.
	Method string
	// Path is the exact path to expose.
	Path string
	// UpstreamPath is the optional backend target path (relative to the provider
	// base URL) that requests for Path should be forwarded to, e.g. "/embeddings".
	// When empty, core falls back to deriving it from Path by stripping a leading "/v1".
	UpstreamPath string `json:"upstream_path,omitempty"`
	// Handler processes matching data-plane requests.
	Handler DataPlaneHandler `json:"-"`
}

// dataPlaneRouteWire is the JSON form of DataPlaneRoute. Both the snake_case and
// the Go-style spelling of UpstreamPath are accepted: the registration payload
// is hand-written by plugin authors, and a silently dropped target would make
// the route forward to the wrong endpoint.
type dataPlaneRouteWire struct {
	Method         string `json:"Method"`
	Path           string `json:"Path"`
	UpstreamPath   string `json:"upstream_path"`
	UpstreamPathGo string `json:"UpstreamPath"`
}

// UnmarshalJSON decodes a route declaration, accepting both UpstreamPath spellings.
func (r *DataPlaneRoute) UnmarshalJSON(data []byte) error {
	var wire dataPlaneRouteWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	r.Method = wire.Method
	r.Path = wire.Path
	r.UpstreamPath = wire.UpstreamPath
	if r.UpstreamPath == "" {
		r.UpstreamPath = wire.UpstreamPathGo
	}
	return nil
}

// DataPlaneHandler handles one plugin-owned public data-plane route.
type DataPlaneHandler interface {
	HandleDataPlane(context.Context, DataPlaneRequest) (DataPlaneResponse, error)
}

// DataPlaneRequest describes a public data-plane request.
// It shares the Management API request transport contract.
type DataPlaneRequest = ManagementRequest

// DataPlaneResponse describes a public data-plane response.
// It shares the Management API response transport contract.
type DataPlaneResponse = ManagementResponse

// UsageRecord describes request usage and billing metadata.
type UsageRecord struct {
	// RequestID uniquely identifies this specific model execution instance (UUID v4).
	RequestID string
	// TraceID identifies the parent inbound HTTP request when available (8-character hex).
	TraceID string
	// SelectionID identifies the scheduler selection decision that produced this usage record when available.
	SelectionID string
	// Provider identifies the upstream provider.
	Provider string
	// BaseURL is the upstream base URL configured for the request/credential when available.
	BaseURL string
	// ExecutorType identifies the executor implementation.
	ExecutorType string
	// Model is the model used for the request.
	Model string
	// Alias is the user-facing model alias when one was used.
	Alias string
	// APIKey is the client API key identifier when available.
	APIKey string
	// IsNativeKey reports whether the client API key was authenticated by CPA's native config provider.
	IsNativeKey bool
	// AccessProvider identifies the client request authentication provider (e.g. "config-inline" or plugin ID).
	AccessProvider string
	// SessionID identifies the session when present.
	SessionID string
	// ParentSessionID identifies the parent session in a hierarchy or fork.
	ParentSessionID string
	// AuthID identifies the selected credential.
	AuthID string
	// AuthIndex identifies the credential index when applicable.
	AuthIndex string
	// AccountID identifies the optional operator-configured logical account for configured API keys.
	AccountID string
	// AuthType identifies the credential type.
	AuthType string
	// Source identifies the request source or integration.
	Source string
	// ReasoningEffort records the requested reasoning effort.
	ReasoningEffort string
	// ServiceTier records the tier requested by the original client.
	ServiceTier string
	// EffectiveServiceTier records the tier in the final outbound request after
	// protocol translation and payload defaults or overrides.
	EffectiveServiceTier string
	// ResponseServiceTier stores the final tier reported by the upstream response.
	ResponseServiceTier string
	// ResponseModel stores the model name reported by the upstream response, empty when unknown.
	ResponseModel string
	// Generate reports whether the client requested actual generation.
	// The host normalizes omitted usage.Record values to true before delivery.
	Generate bool
	// Stream reports whether the request was executed in streaming mode.
	Stream bool
	// RequestedAt is the time the request was received.
	RequestedAt time.Time
	// Latency is the total request latency.
	Latency time.Duration
	// TTFT is the time to first token for streaming requests.
	TTFT time.Duration
	// Failed reports whether the request failed.
	Failed bool
	// Failure contains failure details when Failed is true.
	Failure UsageFailure
	// Detail contains token usage counters.
	Detail UsageDetail
	// ResponseHeaders contains selected upstream response headers.
	ResponseHeaders http.Header
}

// UsageFailure describes an upstream or executor failure.
type UsageFailure struct {
	// StatusCode is the HTTP status code associated with the failure.
	StatusCode int
	// Body contains the failure response body or message.
	Body string
}

// UsageDetail contains token accounting counters.
type UsageDetail struct {
	// InputTokens is the prompt or input token count.
	InputTokens int64
	// OutputTokens is the completion or output token count.
	OutputTokens int64
	// ReasoningTokens is the reasoning token count.
	ReasoningTokens int64
	// CachedTokens is the total cached token count.
	CachedTokens int64
	// CacheReadTokens is the cache read token count.
	CacheReadTokens int64
	// CacheCreationTokens is the cache creation token count.
	CacheCreationTokens int64
	// TotalTokens is the total token count.
	TotalTokens int64

	// CacheCreation5mTokens is the optional 5-minute TTL cache creation token count.
	CacheCreation5mTokens *int64
	// CacheCreation1hTokens is the optional 1-hour TTL cache creation token count.
	CacheCreation1hTokens *int64
	// TextInputTokens is the optional text input token count.
	TextInputTokens *int64
	// ImageInputTokens is the optional image input token count.
	ImageInputTokens *int64
	// AudioInputTokens is the optional audio input token count.
	AudioInputTokens *int64
	// VideoInputTokens is the optional video input token count.
	VideoInputTokens *int64
	// FileInputTokens is the optional file input token count.
	FileInputTokens *int64
	// CachedTextTokens is the optional cached text token count.
	CachedTextTokens *int64
	// CachedImageTokens is the optional cached image token count.
	CachedImageTokens *int64
	// CachedAudioTokens is the optional cached audio token count.
	CachedAudioTokens *int64
	// TextOutputTokens is the optional text output token count.
	TextOutputTokens *int64
	// ImageOutputTokens is the optional image output token count.
	ImageOutputTokens *int64
	// AudioOutputTokens is the optional audio output token count.
	AudioOutputTokens *int64
	// Measurements holds optional upstream-metered usage values reported alongside token accounting.
	// Stored as a slice pointer so UsageDetail remains comparable.
	Measurements *[]UsageMeasurement `json:"measurements,omitempty"`
}

// MeasurementSlice returns a deep copy of UsageDetail.Measurements when present.
func (d UsageDetail) MeasurementSlice() []UsageMeasurement {
	if d.Measurements == nil {
		return nil
	}
	return CloneUsageMeasurements(*d.Measurements)
}

// QuotaProvider surfaces credential quota, balance, and billing information for management clients.
type QuotaProvider interface {
	// Identifier returns the provider key handled by this quota provider.
	Identifier() string
	// DescribeQuota returns metadata and supported provider keys for this quota provider.
	DescribeQuota(context.Context, QuotaDescribeRequest) (QuotaDescribeResponse, error)
	// FetchQuota retrieves normalized quota information for a credential.
	FetchQuota(context.Context, QuotaFetchRequest) (QuotaFetchResponse, error)
	// ResetQuota resets quota or usage for a credential if supported.
	ResetQuota(context.Context, QuotaResetRequest) (QuotaResetResponse, error)
}

// QuotaDescribeRequest carries host context for describing quota capabilities.
type QuotaDescribeRequest struct {
	// Plugin is the metadata of the plugin being queried.
	Plugin Metadata `json:"plugin,omitempty"`
}

// QuotaDescribeResponse describes supported providers and capabilities of a quota provider.
type QuotaDescribeResponse struct {
	// SupportedProviders lists provider keys supported by this quota provider.
	SupportedProviders []string `json:"supported_providers,omitempty"`
	// DisplayName is a user-facing label for this quota provider.
	DisplayName string `json:"display_name,omitempty"`
	// SupportsReset reports whether this provider supports resetting quota.
	SupportsReset bool `json:"supports_reset,omitempty"`
}

// QuotaFetchRequest carries credential context for querying quota.
type QuotaFetchRequest struct {
	// AuthIndex identifies the credential index.
	AuthIndex string `json:"auth_index"`
	// AuthID identifies the credential ID.
	AuthID string `json:"auth_id"`
	// Provider identifies the credential provider.
	Provider string `json:"provider"`
	// StorageJSON contains provider-owned persisted auth data.
	StorageJSON []byte `json:"storage_json,omitempty"`
	// Metadata contains mutable host-managed auth metadata.
	Metadata map[string]any `json:"metadata,omitempty"`
	// Attributes contains immutable routing and provider attributes.
	Attributes map[string]string `json:"attributes,omitempty"`
	// Host contains relevant host configuration.
	Host HostConfigSummary `json:"host,omitempty"`
	// HTTPClient executes upstream HTTP requests through host transport policy.
	HTTPClient HostHTTPClient `json:"-"`
}

// QuotaSubscription describes plan and tier information in normalized quota.
type QuotaSubscription struct {
	Plan     string `json:"plan,omitempty"`
	TierName string `json:"tierName,omitempty"`
	TierID   string `json:"tierId,omitempty"`
}

// UnmarshalJSON supports both camelCase and snake_case field names.
func (s *QuotaSubscription) UnmarshalJSON(data []byte) error {
	type Alias QuotaSubscription
	aux := struct {
		*Alias
		AltTierName string `json:"tier_name"`
		AltTierID   string `json:"tier_id"`
	}{
		Alias: (*Alias)(s),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if s.TierName == "" && aux.AltTierName != "" {
		s.TierName = aux.AltTierName
	}
	if s.TierID == "" && aux.AltTierID != "" {
		s.TierID = aux.AltTierID
	}
	return nil
}

// QuotaGroup describes a group of quota buckets in normalized quota.
type QuotaGroup struct {
	DisplayName string        `json:"displayName,omitempty"`
	Buckets     []QuotaBucket `json:"buckets,omitempty"`
}

// UnmarshalJSON supports both camelCase and snake_case field names.
func (g *QuotaGroup) UnmarshalJSON(data []byte) error {
	type Alias QuotaGroup
	aux := struct {
		*Alias
		AltDisplayName string `json:"display_name"`
	}{
		Alias: (*Alias)(g),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if g.DisplayName == "" && aux.AltDisplayName != "" {
		g.DisplayName = aux.AltDisplayName
	}
	return nil
}

// QuotaBucket describes a single quota window or limit bucket.
type QuotaBucket struct {
	Window            string  `json:"window,omitempty"`
	RemainingFraction float64 `json:"remainingFraction"`
	ResetTime         string  `json:"resetTime,omitempty"`
	Description       string  `json:"description,omitempty"`
}

// UnmarshalJSON supports both camelCase and snake_case field names.
func (b *QuotaBucket) UnmarshalJSON(data []byte) error {
	type Alias QuotaBucket
	aux := struct {
		*Alias
		RemainingFraction    *float64 `json:"remainingFraction"`
		AltRemainingFraction *float64 `json:"remaining_fraction"`
		AltResetTime         string   `json:"reset_time"`
	}{
		Alias: (*Alias)(b),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if aux.RemainingFraction != nil {
		b.RemainingFraction = *aux.RemainingFraction
	} else if aux.AltRemainingFraction != nil {
		b.RemainingFraction = *aux.AltRemainingFraction
	}
	if b.ResetTime == "" && aux.AltResetTime != "" {
		b.ResetTime = aux.AltResetTime
	}
	return nil
}

// QuotaMetric is a provider-defined, bounded numeric account summary for management UI rendering.
// Format is "number" or "currency"; Currency is an ISO 4217 code when Format is "currency".
type QuotaMetric struct {
	Key      string  `json:"key"`
	Label    string  `json:"label"`
	Value    float64 `json:"value"`
	Unit     string  `json:"unit,omitempty"`
	Format   string  `json:"format,omitempty"`
	Currency string  `json:"currency,omitempty"`
}

// QuotaFetchResponse carries normalized quota information for management UI rendering.
type QuotaFetchResponse struct {
	Subscription       *QuotaSubscription `json:"subscription,omitempty"`
	Summary            []QuotaMetric      `json:"summary,omitempty"`
	ServerTimeOffsetMs int64              `json:"serverTimeOffsetMs,omitempty"`
	Groups             []QuotaGroup       `json:"groups,omitempty"`
}

// UnmarshalJSON supports both camelCase and snake_case field names.
func (r *QuotaFetchResponse) UnmarshalJSON(data []byte) error {
	type Alias QuotaFetchResponse
	aux := struct {
		*Alias
		AltServerTimeOffsetMs int64 `json:"server_time_offset_ms"`
	}{
		Alias: (*Alias)(r),
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if r.ServerTimeOffsetMs == 0 && aux.AltServerTimeOffsetMs != 0 {
		r.ServerTimeOffsetMs = aux.AltServerTimeOffsetMs
	}
	return nil
}

// QuotaResetRequest carries credential context for resetting quota.
type QuotaResetRequest struct {
	// AuthIndex identifies the credential index.
	AuthIndex string `json:"auth_index"`
	// AuthID identifies the credential ID.
	AuthID string `json:"auth_id"`
	// Provider identifies the credential provider.
	Provider string `json:"provider"`
	// StorageJSON contains provider-owned persisted auth data.
	StorageJSON []byte `json:"storage_json,omitempty"`
	// Metadata contains mutable host-managed auth metadata.
	Metadata map[string]any `json:"metadata,omitempty"`
	// Attributes contains immutable routing and provider attributes.
	Attributes map[string]string `json:"attributes,omitempty"`
	// Host contains relevant host configuration.
	Host HostConfigSummary `json:"host,omitempty"`
	// HTTPClient executes upstream HTTP requests through host transport policy.
	HTTPClient HostHTTPClient `json:"-"`
}

// QuotaResetResponse returns the result of a quota reset action.
type QuotaResetResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message,omitempty"`
}

// CompactionProvider optionally takes over local Responses compaction summary
// generation, capsule sealing, and replay expansion at executor compaction boundaries.
type CompactionProvider interface {
	Compact(context.Context, CompactionRequest) (CompactionResponse, error)
	SealCompaction(context.Context, CompactionSealRequest) (CompactionSealResponse, error)
	ExpandCompaction(context.Context, CompactionExpandRequest) (CompactionExpandResponse, error)
}

// CompactionUsage carries token usage counters reported for a compaction summary.
type CompactionUsage struct {
	InputTokens     int `json:"input_tokens,omitempty"`
	OutputTokens    int `json:"output_tokens,omitempty"`
	TotalTokens     int `json:"total_tokens,omitempty"`
	CachedTokens    int `json:"cached_tokens,omitempty"`
	ReasoningTokens int `json:"reasoning_tokens,omitempty"`
}

// CompactionRequest describes a local Responses compaction turn offered to a compaction plugin.
type CompactionRequest struct {
	// Plugin is the metadata of the plugin being executed.
	Plugin Metadata `json:"plugin,omitempty"`
	// PluginID is the host-local plugin identifier for the provider being executed.
	PluginID string `json:"plugin_id,omitempty"`
	// RequestID uniquely identifies one model execution when available.
	RequestID string `json:"request_id,omitempty"`
	// TraceID identifies the parent inbound HTTP request when available.
	TraceID string `json:"trace_id,omitempty"`
	// Provider identifies the built-in executor handling this request.
	Provider string `json:"provider,omitempty"`
	// Model is the current execution model (may include thinking suffix).
	Model string `json:"model,omitempty"`
	// BaseModel is the normalized execution model without thinking suffix.
	BaseModel string `json:"base_model,omitempty"`
	// RequestedModel is the original client-requested model before alias/pool rewriting.
	RequestedModel string `json:"requested_model,omitempty"`
	// SourceFormat is the original client protocol format.
	SourceFormat string `json:"source_format,omitempty"`
	// Alt is the alternate route hint ("responses/compact" or "").
	Alt string `json:"alt,omitempty"`
	// Stream reports whether the downstream caller expects streaming SSE output.
	Stream bool `json:"stream,omitempty"`
	// Headers contains the current request headers.
	Headers http.Header `json:"headers,omitempty"`
	// Body contains the compaction source payload with prior recognized capsules already expanded.
	Body []byte `json:"body,omitempty"`
	// DefaultSummaryPrompt is the host's default single-sentence summary prompt.
	DefaultSummaryPrompt string `json:"default_summary_prompt,omitempty"`
	// CallerScope carries the opaque caller scope handle when available.
	CallerScope string `json:"caller_scope,omitempty"`
	// Metadata is a best-effort cloned context snapshot. Treat it as read-only and JSON-like.
	Metadata map[string]any `json:"metadata,omitempty"`
}

// CompactionResponse returns a compaction plugin decision for a local compaction turn.
//
// When Handled is false, the host falls through to the next plugin or built-in compaction.
// When Handled is true:
//   - If Reject is true, the host fails the request with RejectStatusCode (default 502).
//   - If Summary or EncryptedContent is non-empty, the host takes the plugin's direct result
//     (sealing Summary if EncryptedContent is empty) and wraps it into response.compaction JSON or SSE.
//   - Otherwise, if SummaryBody or SummaryPrompt is non-empty, the selected built-in executor runs the
//     upstream summary request with its selected auth, usage accounting, payload rules, and Home lifecycle intact.
type CompactionResponse struct {
	// Handled reports whether the plugin handled this compaction turn.
	Handled bool `json:"handled"`
	// SummaryPrompt overrides the built-in summary prompt text when the executor runs the summary turn.
	SummaryPrompt string `json:"summary_prompt,omitempty"`
	// SummaryBody overrides the OpenAI Responses request payload sent by the executor for the summary turn.
	SummaryBody []byte `json:"summary_body,omitempty"`
	// Summary is the plaintext summary text produced directly by the plugin.
	Summary string `json:"summary,omitempty"`
	// EncryptedContent is a pre-sealed opaque compaction capsule produced directly by the plugin.
	EncryptedContent string `json:"encrypted_content,omitempty"`
	// ItemID optionally sets the compaction output item ID.
	ItemID string `json:"item_id,omitempty"`
	// ResponseID optionally sets the compaction response ID.
	ResponseID string `json:"response_id,omitempty"`
	// Headers optionally supplies response headers when taking over summary generation directly.
	Headers http.Header `json:"headers,omitempty"`
	// Usage optionally supplies token usage counters when taking over summary generation directly.
	Usage *CompactionUsage `json:"usage,omitempty"`
	// Reject explicitly fails this compaction request instead of falling back to built-in compaction.
	Reject bool `json:"reject,omitempty"`
	// RejectStatusCode optionally sets the HTTP status code (400-599) when Reject is true.
	RejectStatusCode int `json:"reject_status_code,omitempty"`
	// RejectMessage optionally sets the error message when Reject is true.
	RejectMessage string `json:"reject_message,omitempty"`
}

// CompactionSealRequest asks a compaction plugin to seal plaintext summary text into an opaque capsule.
type CompactionSealRequest struct {
	Plugin         Metadata       `json:"plugin,omitempty"`
	PluginID       string         `json:"plugin_id,omitempty"`
	RequestID      string         `json:"request_id,omitempty"`
	TraceID        string         `json:"trace_id,omitempty"`
	Provider       string         `json:"provider,omitempty"`
	Model          string         `json:"model,omitempty"`
	BaseModel      string         `json:"base_model,omitempty"`
	RequestedModel string         `json:"requested_model,omitempty"`
	Summary        string         `json:"summary"`
	CallerScope    string         `json:"caller_scope,omitempty"`
	Metadata       map[string]any `json:"metadata,omitempty"`
}

// CompactionSealResponse returns a plugin-sealed compaction capsule.
type CompactionSealResponse struct {
	Handled          bool   `json:"handled"`
	EncryptedContent string `json:"encrypted_content,omitempty"`
	ItemID           string `json:"item_id,omitempty"`
	ResponseID       string `json:"response_id,omitempty"`
}

// CompactionExpandRequest asks a compaction plugin to recognize and expand a custom replayed compaction item.
type CompactionExpandRequest struct {
	Plugin           Metadata       `json:"plugin,omitempty"`
	PluginID         string         `json:"plugin_id,omitempty"`
	RequestID        string         `json:"request_id,omitempty"`
	TraceID          string         `json:"trace_id,omitempty"`
	Provider         string         `json:"provider,omitempty"`
	Model            string         `json:"model,omitempty"`
	BaseModel        string         `json:"base_model,omitempty"`
	RequestedModel   string         `json:"requested_model,omitempty"`
	ItemID           string         `json:"item_id,omitempty"`
	EncryptedContent string         `json:"encrypted_content,omitempty"`
	RawItem          []byte         `json:"raw_item,omitempty"`
	CallerScope      string         `json:"caller_scope,omitempty"`
	Metadata         map[string]any `json:"metadata,omitempty"`
}

// CompactionExpandResponse returns the expanded replay content for a plugin-recognized compaction item.
type CompactionExpandResponse struct {
	Handled          bool              `json:"handled"`
	Summary          string            `json:"summary,omitempty"`
	ReplacementItems []json.RawMessage `json:"replacement_items,omitempty"`
	Reject           bool              `json:"reject,omitempty"`
	RejectStatusCode int               `json:"reject_status_code,omitempty"`
	RejectMessage    string            `json:"reject_message,omitempty"`
}
