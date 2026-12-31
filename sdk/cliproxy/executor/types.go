package executor

import (
	"context"
	"net/http"
	"net/url"

	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// RequestedModelMetadataKey stores the client-requested model name in Options.Metadata.
const RequestedModelMetadataKey = "requested_model"

// RequestPathMetadataKey stores the inbound HTTP request path (e.g. "/v1/images/generations") in Options.Metadata.
// It is optional and may be absent for non-HTTP executions.
const RequestPathMetadataKey = "request_path"

// PluginUpstreamPathMetadataKey stores the backend target path (relative to the
// provider base URL, e.g. "/embeddings") declared by a plugin data-plane route
// in Options.Metadata. It is set only for model executions issued by a plugin
// while serving one of its registered data-plane requests; native routes never
// carry it, so executors may treat its presence as an explicit request to
// forward the payload to that path verbatim.
const PluginUpstreamPathMetadataKey = "plugin_upstream_path"

// RequestIDMetadataKey stores the host request lifecycle identifier in Options.Metadata.
const RequestIDMetadataKey = "request_id"

// TraceIDMetadataKey stores the inbound request trace identifier in Options.Metadata.
const TraceIDMetadataKey = "trace_id"

// DisallowFreeAuthMetadataKey instructs auth selection to skip known free-tier credentials.
const DisallowFreeAuthMetadataKey = "disallow_free_auth"

// RequireImageGenerationMetadataKey marks /v1/images/* requests so auth selection
// enforces per-credential disable-image-generation eligibility.
const RequireImageGenerationMetadataKey = "require_image_generation"

// GlobalDisableImageGenerationAllMetadataKey indicates global disable-image-generation
// is set to true (all), restricting /v1/images/* selection to credentials that explicitly
// override disable-image-generation to an images-enabled mode.
const GlobalDisableImageGenerationAllMetadataKey = "global_disable_image_generation_all"

// AuthSelectionModelMetadataKey overrides the model used only for auth selection.
const AuthSelectionModelMetadataKey = "auth_selection_model"

// ReasoningEffortMetadataKey stores the client-requested reasoning effort for usage logs.
const ReasoningEffortMetadataKey = "reasoning_effort"

// ServiceTierMetadataKey stores the client-requested service tier for usage logs.
const ServiceTierMetadataKey = "service_tier"

// GenerateMetadataKey stores whether the client requested actual generation for usage logs.
// Missing or true means generation is enabled; only an explicit false disables generation.
const GenerateMetadataKey = "generate"

const (
	// PinnedAuthMetadataKey locks execution to a specific auth ID.
	PinnedAuthMetadataKey = "pinned_auth_id"
	// ExcludedAuthIDsMetadataKey excludes specific auth IDs from selection for the current attempt.
	ExcludedAuthIDsMetadataKey = "excluded_auth_ids"
	// SelectionIDMetadataKey stores the per-selection ID generated for a plugin scheduler pick.
	SelectionIDMetadataKey = "selection_id"
	// SelectedAuthMetadataKey stores the auth ID selected by the scheduler.
	SelectedAuthMetadataKey = "selected_auth_id"
	// SelectedAuthCallbackMetadataKey carries an optional callback invoked with the selected auth ID.
	SelectedAuthCallbackMetadataKey = "selected_auth_callback"
	// SelectedAuthIndexMetadataKey stores the stable index of the auth selected by the scheduler.
	SelectedAuthIndexMetadataKey = "selected_auth_index"
	// SelectedAuthIndexCallbackMetadataKey carries an optional callback invoked with the selected auth index.
	SelectedAuthIndexCallbackMetadataKey = "selected_auth_index_callback"
	// FinalizedResponseFormatCallbackMetadataKey carries an optional callback invoked with the effective response_format after payload rules.
	FinalizedResponseFormatCallbackMetadataKey = "finalized_response_format_callback"
	// ExecutionSessionMetadataKey identifies a long-lived downstream execution session.
	ExecutionSessionMetadataKey = "execution_session_id"
	// DerivedSessionIDMetadataKey stores a stable session identity inferred from request context.
	// It may be used to derive a provider session identity.
	DerivedSessionIDMetadataKey = "derived_session_id"
	// LCPAffinitySessionIDMetadataKey stores an LCP-only routing identity. Executors
	// must not use it as a provider conversation or execution-session identity. The
	// current phase also keeps it out of SessionTree topology until downstream wiring exists.
	LCPAffinitySessionIDMetadataKey = "lcp_affinity_session_id"
	// CanonicalSessionIDMetadataKey stores the single unified session identity reconciled
	// across explicit harness headers, body fields, execution sessions, LCP inference,
	// and fallback context derivation for unified debugging and cross-subsystem tracing.
	CanonicalSessionIDMetadataKey = "canonical_session_id"
	// ParentSessionIDMetadataKey stores the parent session identity for hierarchical sessions and forks.
	// For top-level Merkle LCP forks, it represents the deterministic Merkle prefix hash at the divergence point.
	ParentSessionIDMetadataKey = "parent_session_id"
	// IsForkMetadataKey indicates whether the request represents a conversational branch or fork.
	IsForkMetadataKey = "is_fork"
	// IsCompactionMetadataKey indicates whether the request represents a context compaction continuation.
	IsCompactionMetadataKey = "is_compaction"
	// NodeKindMetadataKey indicates the session DAG topology kind ("compaction", "fork", or "trunk").
	NodeKindMetadataKey = "node_kind"
	// LCPTailFingerprintsMetadataKey stores the actual trailing turn fingerprints for context compaction matching.
	LCPTailFingerprintsMetadataKey = "lcp_tail_fingerprints"
	// LCPEnvironmentDigestMetadataKey stores the environment digest across all system and developer instructions.
	LCPEnvironmentDigestMetadataKey = "lcp_environment_digest"
	// LCPAccessGenerationMetadataKey stores the monotonic access generation when an LCP entry was touched or bound.
	LCPAccessGenerationMetadataKey = "lcp_access_generation"
	// LCPFingerprintMetadataKey stores bounded request-scoped turn fingerprints so
	// SessionAffinitySelector.OnResult can avoid reparsing the original payload.
	LCPFingerprintMetadataKey = "lcp_fingerprints"
	// LCPMinPrefixLengthMetadataKey stores the minimum eligible prefix boundary for
	// the bounded LCP fingerprint sequence.
	LCPMinPrefixLengthMetadataKey = "lcp_min_prefix_length"
	// CallerScopeMetadataKey isolates inferred session identities between downstream callers.
	CallerScopeMetadataKey = "caller_scope"
	// SessionAffinityProviderMetadataKey carries the affinity selection namespace
	// (provider string, e.g. the literal "mixed" pool key) used by SessionAffinitySelector.Pick,
	// so OnResult keys the session cache identically to how selection read it.
	SessionAffinityProviderMetadataKey = "session_affinity_provider"
	// SessionAffinityModelMetadataKey carries the model used during session affinity selection.
	SessionAffinityModelMetadataKey = "session_affinity_model"
	// CrossAccountFailoverMetadataKey indicates that the current execution attempt failed over
	// to a different credential than the session's previously bound or attempted auth.
	CrossAccountFailoverMetadataKey = "cross_account_failover"
)

// Request encapsulates the translated payload that will be sent to a provider executor.
type Request struct {
	// Model is the upstream model identifier after translation.
	Model string
	// Payload is the provider specific JSON payload.
	Payload []byte
	// Format represents the provider payload schema.
	Format sdktranslator.Format
	// Metadata carries optional provider specific execution hints.
	Metadata map[string]any
}

// RequestBeforeAuthInterceptor rewrites a follow-up request on a bound session before after-auth interception.
type RequestBeforeAuthInterceptor func(context.Context, RequestAfterAuthInterceptRequest) RequestAfterAuthInterceptResponse

// RequestAfterAuthInterceptor rewrites a request after credential selection and before executor translation.
type RequestAfterAuthInterceptor func(context.Context, RequestAfterAuthInterceptRequest) RequestAfterAuthInterceptResponse

// RequestAfterAuthInterceptRequest describes a selected-auth request before executor translation.
type RequestAfterAuthInterceptRequest struct {
	// SourceFormat is the original client protocol format.
	SourceFormat sdktranslator.Format
	// ToFormat is the selected upstream protocol format.
	ToFormat sdktranslator.Format
	// Model is the selected upstream model for this attempt.
	Model string
	// RequestedModel is the client-requested model before alias/model-pool rewriting.
	RequestedModel string
	// Stream reports whether the request expects streaming output.
	Stream bool
	// Headers contains the current upstream request headers.
	Headers http.Header
	// Body contains the current request payload. Treat it as read-only; modifications must be returned in RequestAfterAuthInterceptResponse.Body.
	Body []byte
	// Metadata is a best-effort cloned context snapshot. Treat it as read-only and JSON-like.
	Metadata map[string]any
}

// RequestAfterAuthInterceptResponse returns selected-auth request modifications.
type RequestAfterAuthInterceptResponse struct {
	// Path optionally overrides the inbound request path in Options.Metadata[RequestPathMetadataKey].
	Path string
	// Headers replaces matching current request headers and preserves headers not mentioned here.
	Headers http.Header
	// Body replaces the current request body only when non-empty.
	Body []byte
	// ClearHeaders explicitly removes current request headers before Headers is applied.
	ClearHeaders []string
	// Terminate prevents the selected executor from receiving the request.
	Terminate bool
	// TerminateScope narrows Terminate for after-auth interceptors.
	// Empty or "request" terminates the whole request; "credential" refuses only
	// the selected credential for this request so selection continues with the
	// next candidate. Unknown values behave as "request".
	TerminateScope string
	// StatusCode is the downstream HTTP status used when Terminate is true.
	StatusCode int
	// ResponseHeaders contains downstream response headers used when Terminate is true.
	ResponseHeaders http.Header
	// ResponseBody contains the downstream response body used when Terminate is true.
	ResponseBody []byte
}

// RequestTerminatedError carries a plugin-defined downstream response without executing upstream.
type RequestTerminatedError struct {
	HTTPStatus int
	Header     http.Header
	Body       []byte
}

func (e *RequestTerminatedError) Error() string {
	return "request terminated by plugin"
}

// StatusCode returns the plugin-defined downstream HTTP status.
func (e *RequestTerminatedError) StatusCode() int {
	if e == nil {
		return 0
	}
	return e.HTTPStatus
}

// ResponseHeaders returns a copy of the plugin-defined downstream headers.
func (e *RequestTerminatedError) ResponseHeaders() http.Header {
	if e == nil {
		return nil
	}
	return e.Header.Clone()
}

// ResponseBody returns a copy of the plugin-defined downstream body.
func (e *RequestTerminatedError) ResponseBody() []byte {
	if e == nil {
		return nil
	}
	return append([]byte(nil), e.Body...)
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

// WebSocketResponseObserver receives upstream WebSocket response events during execution.
type WebSocketResponseObserver func(context.Context, WebSocketResponseEvent)

// CompactionUsage carries token usage counters reported by a compaction hook.
type CompactionUsage struct {
	InputTokens     int
	OutputTokens    int
	TotalTokens     int
	CachedTokens    int
	ReasoningTokens int
}

// CompactionHookRequest describes a local Responses compaction turn for an executor hook.
type CompactionHookRequest struct {
	Provider             string
	Model                string
	BaseModel            string
	RequestedModel       string
	SourceFormat         string
	Alt                  string
	Stream               bool
	Headers              http.Header
	Body                 []byte
	DefaultSummaryPrompt string
	Metadata             map[string]any
}

// CompactionHookResponse returns a compaction hook decision.
type CompactionHookResponse struct {
	Handled          bool
	SummaryPrompt    string
	SummaryBody      []byte
	Summary          string
	EncryptedContent string
	ItemID           string
	ResponseID       string
	Headers          http.Header
	Usage            *CompactionUsage
	Reject           bool
	RejectStatusCode int
	RejectMessage    string
	// NestedExecution reports that the hook performed an internal host model execution,
	// so the caller must not double-publish usage for the same summary turn.
	NestedExecution bool
}

// CompactionSealHookRequest asks a compaction hook to seal summary text into an opaque capsule.
type CompactionSealHookRequest struct {
	Provider       string
	Model          string
	BaseModel      string
	RequestedModel string
	Summary        string
	Metadata       map[string]any
}

// CompactionSealHookResponse returns a hook-sealed compaction capsule.
type CompactionSealHookResponse struct {
	Handled          bool
	EncryptedContent string
	ItemID           string
	ResponseID       string
}

// CompactionExpandHookRequest asks a compaction hook to recognize and expand a custom compaction item.
type CompactionExpandHookRequest struct {
	Provider         string
	Model            string
	BaseModel        string
	RequestedModel   string
	ItemID           string
	EncryptedContent string
	RawItem          []byte
	Metadata         map[string]any
}

// CompactionExpandHookResponse returns the expanded replay content for a custom compaction item.
type CompactionExpandHookResponse struct {
	Handled          bool
	Summary          string
	ReplacementItems [][]byte
	Reject           bool
	RejectStatusCode int
	RejectMessage    string
}

// CompactionHooks lets plugins participate in local Responses compaction summary generation,
// capsule sealing, and replay expansion while keeping executor routing, auth, usage, and Home intact.
type CompactionHooks struct {
	Compact func(context.Context, CompactionHookRequest) CompactionHookResponse
	Seal    func(context.Context, CompactionSealHookRequest) CompactionSealHookResponse
	Expand  func(context.Context, CompactionExpandHookRequest) CompactionExpandHookResponse
}

// Options controls execution behavior for both streaming and non-streaming calls.
type Options struct {
	// Stream toggles streaming mode.
	Stream bool
	// Alt carries optional alternate format hint (e.g. SSE JSON key).
	Alt string
	// Headers are forwarded to the provider request builder.
	Headers http.Header
	// Query contains optional query string parameters.
	Query url.Values
	// OriginalRequest preserves the inbound request bytes prior to translation.
	OriginalRequest []byte
	// SourceFormat identifies the inbound schema.
	SourceFormat sdktranslator.Format
	// AntigravityNativeSafetyEnums identifies native AICode numeric safety categories
	// for SDK callers providing FormatAntigravity. Set it only when the producer
	// is known to use the AICode schema, not for Vertex or mixed-format input.
	AntigravityNativeSafetyEnums bool
	// ResponseFormat identifies the downstream response schema.
	// Empty means responses should use SourceFormat for backward compatibility.
	ResponseFormat sdktranslator.Format
	// Metadata carries extra execution hints shared across selection and executors.
	Metadata map[string]any
	// WebsocketCallerScope records frontend authentication before Home dispatch updates
	// the usage identity. An empty captured scope delegates to the forwarded credentials.
	WebsocketCallerScope *string
	// RequestBeforeAuthInterceptor runs before after-auth interception on bound follow-up turns.
	RequestBeforeAuthInterceptor RequestBeforeAuthInterceptor
	// RequestAfterAuthInterceptor runs after credential selection and before executor translation.
	RequestAfterAuthInterceptor RequestAfterAuthInterceptor
	// WebSocketResponseObserver receives upstream WebSocket response events during execution.
	WebSocketResponseObserver WebSocketResponseObserver
	// CompactionHooks optionally allows plugins to take over local Responses compaction
	// summary generation, capsule sealing, and replay expansion.
	CompactionHooks *CompactionHooks
	// ExecutionLifecycle owns Home-dispatched execution resources. Executors must not add it to request metadata.
	ExecutionLifecycle ExecutionLifecycle
	// ProxyURL overrides the credential and global proxy for this execution only.
	// Credential refresh and token exchange must ignore it.
	ProxyURL string
	// KeepTopLevelEffort tells SIWC request-body rules to keep the resolved
	// top-level reasoning.effort when configuration_update items are collapsed.
	KeepTopLevelEffort bool
}

// EnsureMetadata initializes and returns Metadata, ensuring it is non-nil.
func (o *Options) EnsureMetadata() map[string]any {
	if o.Metadata == nil {
		o.Metadata = make(map[string]any)
	}
	return o.Metadata
}

// ResponseFormatOrSource returns the response target format for an execution.
func ResponseFormatOrSource(opts Options) sdktranslator.Format {
	if opts.ResponseFormat != "" {
		return opts.ResponseFormat
	}
	return opts.SourceFormat
}

// Response wraps either a full provider response or metadata for streaming flows.
type Response struct {
	// Payload is the provider response in the executor format.
	Payload []byte
	// Incomplete reports that the upstream execution terminated in an incomplete state
	// (e.g., response.incomplete) even if translated into a normal non-stream payload.
	Incomplete bool
	// Metadata exposes optional structured data for translators.
	Metadata map[string]any
	// Headers carries upstream HTTP response headers for passthrough to clients.
	Headers http.Header
	// StatusCode is the upstream HTTP status when the executor must preserve it
	// verbatim (raw plugin paths). Zero means "use the normal 200".
	StatusCode int
}

// StreamChunk represents a single streaming payload unit emitted by provider executors.
type StreamChunk struct {
	// Payload is the raw provider chunk payload.
	Payload []byte
	// Incomplete reports that the upstream stream ended in an incomplete terminal state
	// (e.g., response.incomplete) even if protocol translation mapped it to a normal chunk.
	Incomplete bool
	// PairedTerminalError reports that this payload chunk is immediately followed
	// by a paired terminal StreamChunk.Err on the same stream.
	PairedTerminalError bool
	// Err reports any terminal error encountered while producing chunks.
	Err error
}

// StreamResult wraps the streaming response, providing both the chunk channel
// and the upstream HTTP response headers captured before streaming begins.
type StreamResult struct {
	// Headers carries upstream HTTP response headers from the initial connection.
	Headers http.Header
	// Chunks is the channel of streaming payload units.
	Chunks <-chan StreamChunk
}

// StatusError represents an error that carries an HTTP-like status code.
// Provider executors should implement this when possible to enable
// better auth state updates on failures (e.g., 401/402/429).
type StatusError interface {
	error
	StatusCode() int
}

// RequestScopedError identifies a failure tied to the current request rather
// than the selected credential. Auth managers should not retry these errors
// across credentials or change credential availability because of them.
type RequestScopedError interface {
	error
	IsRequestScoped() bool
}

// StreamTruncatedError identifies a locally synthesized failure for an
// accepted upstream stream that ended without its terminal frame. The
// upstream generation was already submitted, so auth managers must not cool
// the credential or replay the request on another credential because of it.
type StreamTruncatedError interface {
	error
	IsStreamTruncated() bool
}

// TransientRateLimitError identifies a transient per-model capacity or
// admission rejection (for example a Codex turn_rate_limit_exceeded 429).
// The credential's plan quota is not exhausted, so auth managers must not
// record quota exhaustion or advance the quota exponential backoff for it.
// The rejecting model may still cool until any provider RetryAfter hint.
type TransientRateLimitError interface {
	error
	IsTransientRateLimit() bool
}
