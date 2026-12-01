package home

import (
	"context"
	"time"
)

// SchedulerContext contains only transport-safe request identity, never policy overrides.
type SchedulerContext struct {
	EntryProtocol      string `json:"entry_protocol,omitempty"`
	Stream             bool   `json:"stream,omitempty"`
	RequestID          string `json:"request_id,omitempty"`
	TraceID            string `json:"trace_id,omitempty"`
	ExecutionSessionID string `json:"execution_session_id,omitempty"`
	RequestedModel     string `json:"requested_model,omitempty"`
}

type schedulerContextKey struct{}
type executorPluginsContextKey struct{}
type sessionAliasesContextKey struct{}

// WithSchedulerContext carries request-scoped scheduling inputs through legacy dispatcher interfaces.
func WithSchedulerContext(ctx context.Context, input SchedulerContext) context.Context {
	return context.WithValue(ctx, schedulerContextKey{}, input)
}

// WithExecutorPlugins carries the ready plugin IDs and their supported auth providers.
func WithExecutorPlugins(ctx context.Context, plugins map[string][]string) context.Context {
	return context.WithValue(ctx, executorPluginsContextKey{}, plugins)
}

// WithSessionAliases carries alternative explicit session identifiers (such as
// Antigravity cascade_id aliases) through legacy dispatcher interfaces.
func WithSessionAliases(ctx context.Context, aliases []string) context.Context {
	var copied []string
	if len(aliases) > 0 {
		copied = append([]string(nil), aliases...)
	}
	return context.WithValue(ctx, sessionAliasesContextKey{}, copied)
}

// SessionAliasesFromContext returns a copy of any dispatch session aliases stored in ctx.
func SessionAliasesFromContext(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	aliases, _ := ctx.Value(sessionAliasesContextKey{}).([]string)
	if len(aliases) == 0 {
		return nil
	}
	return append([]string(nil), aliases...)
}

type authDispatchRequest struct {
	SchedulerContext    *SchedulerContext   `json:"scheduler_context,omitempty"`
	Type                string              `json:"type"`
	Model               string              `json:"model"`
	Count               int                 `json:"count"`
	ConcurrencyProtocol int                 `json:"concurrency_protocol,omitempty"`
	ExecutorPlugins     map[string][]string `json:"executor_plugins,omitzero"`
	SessionID           string              `json:"session_id,omitempty"`
	ParentSessionID     string              `json:"parent_session_id,omitempty"`
	SessionAliases      []string            `json:"session_aliases,omitempty"`
	NodeKind            string              `json:"node_kind,omitempty"`
	Headers             map[string]string   `json:"headers,omitempty"`
	CredentialPolicy    string              `json:"credential_policy,omitempty"`
	RetryRound          *int                `json:"retry_round,omitempty"`
	ExcludedAuthIDs     *[]string           `json:"excluded_auth_ids,omitempty"`
	PinnedAuthID        string              `json:"pinned_auth_id,omitempty"`
}

type modelsRequest struct {
	Type    string            `json:"type"`
	Headers map[string]string `json:"headers,omitempty"`
	Query   map[string]string `json:"query,omitempty"`
	Model   string            `json:"model,omitempty"`
}

const LocalExecutorDispatchKind = "local-plugin"

// LocalExecutorDecision is the Home reply for a credential-free plugin route.
type LocalExecutorDecision struct {
	Kind         string `json:"kind"`
	Plugin       string `json:"plugin"`
	Version      string `json:"version"`
	ConfigDigest string `json:"config_digest"`
	Model        string `json:"model"`
	Principal    string `json:"principal"`
	Access       string `json:"access_provider"`
	Error        *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type refreshRequest struct {
	Type                      string `json:"type"`
	AuthIndex                 string `json:"auth_index"`
	ObservedAccessTokenSHA256 string `json:"access_token_sha256,omitempty"`
}

type aicodeTokenRequest struct {
	Type                      string `json:"type"`
	AuthIndex                 string `json:"auth_index"`
	GrantScope                string `json:"grant_scope,omitempty"`
	ObservedAccessTokenSHA256 string `json:"access_token_sha256,omitempty"`
	RejectedAICodeTokenSHA256 string `json:"rejected_aicode_token_sha256,omitempty"`
	ForceRefresh              bool   `json:"force_refresh,omitempty"`
}

type aicodeTokenResponse struct {
	AccessToken               string `json:"access_token,omitempty"`
	ExpiresIn                 int    `json:"expires_in,omitempty"`
	Scope                     string `json:"scope,omitempty"`
	VerifiedGrantScope        string `json:"verified_grant_scope,omitempty"`
	VerifiedAccessTokenSHA256 string `json:"verified_access_token_sha256,omitempty"`
}

type InFlightFrameKind string
type InFlightAccountedStatus string

const (
	InFlightFramePart     InFlightFrameKind       = "part"
	InFlightFrameOverflow InFlightFrameKind       = "overflow"
	InFlightAccounted     InFlightAccountedStatus = "accounted"
	InFlightUnaccounted   InFlightAccountedStatus = "unaccounted"
)

type InFlightAggregate struct {
	CredentialID string                  `json:"credential_id"`
	Model        string                  `json:"model"`
	Status       InFlightAccountedStatus `json:"status"`
	Count        int64                   `json:"count"`
}

type InFlightRequestDetail struct {
	RequestID    string    `json:"request_id"`
	CredentialID string    `json:"credential_id"`
	Model        string    `json:"model"`
	RequestKind  string    `json:"request_kind"`
	StartedAt    time.Time `json:"started_at"`
}

type InFlightSnapshotFrame struct {
	Kind                InFlightFrameKind       `json:"kind"`
	Revision            int64                   `json:"revision"`
	ObservedAt          time.Time               `json:"observed_at"`
	BarrierRevision     int64                   `json:"barrier_revision"`
	PartIndex           *int                    `json:"part_index,omitempty"`
	PartCount           *int                    `json:"part_count,omitempty"`
	DetailsTruncated    bool                    `json:"details_truncated,omitempty"`
	Aggregates          []InFlightAggregate     `json:"aggregates,omitempty"`
	Details             []InFlightRequestDetail `json:"details,omitempty"`
	AggregateGroupCount int                     `json:"aggregate_group_count,omitempty"`
}
