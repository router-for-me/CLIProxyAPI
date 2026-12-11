package management

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk/model"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/routing"
)

func (h *Handler) GetAnalyticsEvent(c *gin.Context) {
	attemptID := c.Param("attempt_id")
	if !model.IsCorrelationID(attemptID) {
		writeAnalyticsInvalid(c, fmt.Errorf("invalid attempt ID"))
		return
	}
	if c.Request.URL.Query().Has("cursor") || c.Request.URL.Query().Has("page_size") {
		writeAnalyticsInvalid(c, fmt.Errorf("pagination is not supported for event detail"))
		return
	}
	query, err := analyticsGETQuery(c.Request.URL.Query(), model.OperationEvents)
	if err != nil {
		writeAnalyticsInvalid(c, err)
		return
	}
	service := h.analyticsService()
	if service == nil {
		writeAnalyticsError(c, cpauk.ErrUnavailable)
		return
	}
	lookup, ok := service.(cpauk.EventLookup)
	if !ok {
		writeAnalyticsError(c, cpauk.ErrUnavailable)
		return
	}
	event, found, err := lookup.EventByAttemptID(c.Request.Context(), attemptID, query)
	if err != nil {
		writeAnalyticsError(c, classifyAnalyticsReadError(err))
		return
	}
	if found {
		setAnalyticsNoStore(c)
		resolveAnalyticsRoutingTrace(h, service, &event)
		var filename *string
		var credentialLabel *string
		if event.CredentialID != nil {
			display := h.analyticsCredentialDisplays(service, event.Provider, []string{*event.CredentialID})[*event.CredentialID]
			filename = display.filename
			credentialLabel = display.label
		}
		c.JSON(http.StatusOK, struct {
			model.Event
			CredentialFilename *string `json:"credential_filename"`
			CredentialLabel    *string `json:"credential_label"`
		}{Event: event, CredentialFilename: filename, CredentialLabel: credentialLabel})
		return
	}
	writeAnalyticsEnvelope(c, http.StatusNotFound, model.ErrorAnalyticsInvalidQuery, "The analytics event was not found.")
}

func resolveAnalyticsRoutingTrace(h *Handler, service cpauk.Service, event *model.Event) {
	if h == nil || event == nil || len(event.RoutingTrace) == 0 {
		return
	}
	var trace routing.Trace
	if err := json.Unmarshal(event.RoutingTrace, &trace); err != nil {
		return
	}
	ids := make([]string, 0, len(trace.Candidates))
	for _, candidate := range trace.Candidates {
		if candidate.ID != "" {
			ids = append(ids, candidate.ID)
		}
	}
	displays := h.analyticsCredentialDisplays(service, "", ids)
	for index := range trace.Candidates {
		candidate := &trace.Candidates[index]
		if display, ok := displays[candidate.ID]; ok {
			if display.label != nil {
				candidate.Label = *display.label
			}
			if candidate.Provider == "" {
				candidate.Provider = display.provider
			}
		}
	}
	if trace.Candidates == nil {
		trace.Candidates = []routing.Candidate{}
	}
	if trace.Rules != nil {
		if trace.Rules.Matched == nil {
			trace.Rules.Matched = []routing.RuleTrace{}
		}
		if trace.Rules.Pool == nil {
			trace.Rules.Pool = []int{}
		}
		for index := range trace.Rules.Matched {
			if trace.Rules.Matched[index].Targets == nil {
				trace.Rules.Matched[index].Targets = []int{}
			}
		}
	}
	if trace.Tier != nil && trace.Tier.Pool == nil {
		trace.Tier.Pool = []int{}
	}
	if encoded, err := json.Marshal(trace); err == nil {
		event.RoutingTrace = encoded
	}
}

type analyticsExportRequest struct {
	Query   model.Query `json:"query"`
	MaxRows int         `json:"max_rows,omitempty"`
	Format  string      `json:"format,omitempty"`
}

func (h *Handler) CreateAnalyticsExport(c *gin.Context) {
	var request analyticsExportRequest
	if err := decodeAnalyticsJSON(c, &request, model.MaxQueryBodyBytes); err != nil {
		writeAnalyticsInvalid(c, err)
		return
	}
	if request.Query.Cursor != "" {
		writeAnalyticsInvalid(c, fmt.Errorf("exports do not accept cursors"))
		return
	}
	if request.Query.Range != nil {
		if err := resolveAnalyticsRange(&request.Query, time.Now().UTC()); err != nil {
			writeAnalyticsInvalid(c, err)
			return
		}
	}
	if err := request.Query.Validate(); err != nil || request.Query.Operation != model.OperationEvents {
		writeAnalyticsInvalid(c, err)
		return
	}
	if request.MaxRows == 0 {
		request.MaxRows = model.MaxExportRows
	}
	if request.MaxRows < 1 || request.MaxRows > model.MaxExportRows {
		writeAnalyticsEnvelope(c, http.StatusRequestEntityTooLarge, model.ErrorAnalyticsExportTooLarge, "The analytics export exceeds the row limit.")
		return
	}
	service := h.analyticsService()
	if service == nil {
		writeAnalyticsError(c, cpauk.ErrUnavailable)
		return
	}
	var output bytes.Buffer
	format := strings.ToLower(strings.TrimSpace(request.Format))
	if format == "" {
		format = "csv"
	}
	var rows int
	var err error
	switch format {
	case "csv":
		rows, err = writeAnalyticsEventsCSV(c.Request.Context(), &output, service.Reader(), request.Query, request.MaxRows)
	case "json":
		rows, err = writeAnalyticsEventsJSON(c.Request.Context(), &output, service.Reader(), request.Query, request.MaxRows)
	default:
		writeAnalyticsInvalid(c, fmt.Errorf("unsupported export format %q", request.Format))
		return
	}
	if err != nil {
		var tooLarge modelExportTooLargeError
		if errors.As(err, &tooLarge) {
			writeAnalyticsEnvelope(c, http.StatusRequestEntityTooLarge, model.ErrorAnalyticsExportTooLarge, "The analytics export exceeds the row limit.")
			return
		}
		writeAnalyticsError(c, classifyAnalyticsReadError(err))
		return
	}
	setAnalyticsNoStore(c)
	contentType, filename := "text/csv; charset=utf-8", "analytics-events.csv"
	if format == "json" {
		contentType, filename = "application/json; charset=utf-8", "analytics-events.json"
	}
	c.Header("Content-Type", contentType)
	c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	c.Header("X-Analytics-Export-Rows", strconv.Itoa(rows))
	c.Data(http.StatusOK, contentType, output.Bytes())
}

var analyticsEventExportColumns = []string{
	"schema_version", "attempt_id", "proxy_request_id", "request_id_quality", "key_id", "requested_at", "provider", "executor_type", "model", "model_original", "requested_alias", "endpoint_class", "auth_type", "credential_id", "credential_id_algorithm", "session_digest", "session_id", "session_source", "session_captured", "pricing_breakdown", "succeeded", "outcome", "failure_hop", "cancellation_source", "upstream_status_code", "error_class", "latency_ms", "time_to_first_token_ms", "generation_time_ms", "service_tier_requested", "service_tier_used", "generated", "input_tokens", "output_tokens", "reasoning_tokens", "cached_tokens", "cache_read_tokens", "cache_creation_tokens", "total_tokens", "accounting_schema", "token_quality", "known_cost_usd", "provider_credits", "price_usd_per_credit", "unpriced_tokens", "price_rule_id", "price_source", "import_batch_id", "source",
	"first_token_latency_ms", "provider_latency_ms", "routing_time_ms", "tokens", "output_timing", "routing_trace", "stream", "reasoning_effort", "requested_reasoning_effort", "throughput", "throughput_estimate", "tokens_per_second", "speed_estimated", "effective_output_tokens_per_second",
	"client_method", "client_path", "received_at", "upstream_method", "upstream_url", "upstream_sent_at", "upstream_usage_raw", "upstream_error_body", "proxy_status_code", "proxy_error", "responded_at",
}

func analyticsEventExportValues(event model.Event) map[string]any {
	values := map[string]any{
		"schema_version": event.SchemaVersion, "attempt_id": event.AttemptID, "proxy_request_id": event.ProxyRequestID, "request_id_quality": event.RequestIDQuality,
		"key_id": event.KeyID, "requested_at": event.RequestedAt, "provider": event.Provider, "executor_type": event.ExecutorType,
		"model": event.Model, "model_original": event.ModelOriginal, "requested_alias": event.RequestedAlias, "endpoint_class": event.EndpointClass, "auth_type": event.AuthType,
		"credential_id": event.CredentialID, "credential_id_algorithm": event.CredentialIDAlgorithm, "session_digest": event.SessionDigest, "session_id": event.SessionID, "session_source": event.SessionSource, "session_captured": event.SessionCaptured, "pricing_breakdown": event.PricingBreakdown, "succeeded": event.Succeeded, "outcome": event.Outcome, "failure_hop": event.FailureHop, "cancellation_source": event.CancellationSource,
		"upstream_status_code": event.UpstreamStatusCode, "error_class": event.ErrorClass, "latency_ms": event.LatencyMS,
		"time_to_first_token_ms": event.TimeToFirstTokenMS, "generation_time_ms": event.GenerationTimeMS, "service_tier_requested": event.ServiceTierRequested, "service_tier_used": event.ServiceTierUsed,
		"generated": event.Generated, "input_tokens": event.Tokens.Input, "output_tokens": event.Tokens.Output, "reasoning_tokens": event.Tokens.Reasoning,
		"cached_tokens": event.Tokens.Cached, "cache_read_tokens": event.Tokens.CacheRead, "cache_creation_tokens": event.Tokens.CacheCreation,
		"total_tokens": event.Tokens.Total, "accounting_schema": event.Tokens.Schema, "token_quality": event.Tokens.Quality,
		"known_cost_usd": event.KnownCost, "provider_credits": event.ProviderCredits, "price_usd_per_credit": event.PriceUSDPerCredit, "unpriced_tokens": event.UnpricedTokens,
		"first_token_latency_ms": event.FirstTokenLatencyMS, "provider_latency_ms": event.ProviderLatencyMS, "routing_time_ms": event.RoutingTimeMS,
		"output_timing": event.OutputTiming, "routing_trace": event.RoutingTrace, "stream": event.Stream, "reasoning_effort": event.ReasoningEffort, "requested_reasoning_effort": event.RequestedReasoningEffort, "throughput": event.ThroughputInfo, "throughput_estimate": event.ThroughputEstimate, "tokens_per_second": event.TokensPerSecond, "speed_estimated": event.SpeedEstimated, "effective_output_tokens_per_second": event.EffectiveOutputTokensPerSecond,
		"tokens": event.Tokens, "client_method": event.ClientMethod, "client_path": event.ClientPath, "received_at": event.ReceivedAt,
		"upstream_method": event.UpstreamMethod, "upstream_url": event.UpstreamURL, "upstream_sent_at": event.UpstreamSentAt,
		"upstream_usage_raw": event.UpstreamUsageRaw, "upstream_error_body": event.UpstreamErrorBody,
		"proxy_status_code": event.ProxyStatusCode, "proxy_error": event.ProxyError, "responded_at": event.RespondedAt,
	}
	values["price_rule_id"], values["price_source"], values["import_batch_id"], values["source"] = event.PriceRuleID, event.PriceSource, event.ImportBatchID, event.Source
	return values
}

type analyticsExportEventsReader interface {
	EventsForExport(context.Context, model.Query) (model.EventPage, error)
}

func readAnalyticsExportEvents(ctx context.Context, reader cpauk.Reader, query model.Query) (model.EventPage, error) {
	if exportReader, ok := reader.(analyticsExportEventsReader); ok {
		return exportReader.EventsForExport(ctx, query)
	}
	return reader.Events(ctx, query)
}

func writeAnalyticsEventsJSON(ctx context.Context, writer io.Writer, reader cpauk.Reader, query model.Query, maxRows int) (int, error) {
	if query.Operation != model.OperationEvents || maxRows < 1 || maxRows > model.MaxExportRows {
		return 0, fmt.Errorf("invalid export query")
	}
	if _, err := io.WriteString(writer, "["); err != nil {
		return 0, err
	}
	encoder := json.NewEncoder(writer)
	written := 0
	first := true
	previousCursor := query.Cursor
	for {
		remaining := maxRows - written
		if remaining <= 0 {
			return written, modelExportTooLargeError{}
		}
		query.PageSize = min(remaining, model.MaxPageSize)
		page, err := readAnalyticsExportEvents(ctx, reader, query)
		if err != nil {
			return written, err
		}
		for _, event := range page.Events {
			if !first {
				if _, err := io.WriteString(writer, ","); err != nil {
					return written, err
				}
			}
			first = false
			if err := encoder.Encode(analyticsEventExportValues(event)); err != nil {
				return written, err
			}
			written++
		}
		if page.Meta.NextCursor == "" {
			break
		}
		if len(page.Events) == 0 || page.Meta.NextCursor == previousCursor {
			return written, cpauk.ErrInternal
		}
		query.Cursor, previousCursor = page.Meta.NextCursor, page.Meta.NextCursor
	}
	if _, err := io.WriteString(writer, "]"); err != nil {
		return written, err
	}
	return written, nil
}
