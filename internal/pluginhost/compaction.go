package pluginhost

import (
	"bytes"
	"context"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

// HasCompactionProviders reports whether at least one active, non-fused compaction plugin is loaded.
func (h *Host) HasCompactionProviders() bool {
	return h.HasCompactionProvidersExcept("")
}

// HasCompactionProvidersExcept reports whether at least one active, non-fused compaction plugin
// other than skipPluginID is loaded.
func (h *Host) HasCompactionProvidersExcept(skipPluginID string) bool {
	if h == nil {
		return false
	}
	skipPluginID = strings.TrimSpace(skipPluginID)
	for _, record := range h.activeRecords() {
		if record.plugin.Capabilities.CompactionProvider != nil &&
			!h.isPluginFused(record.id) &&
			h.recordCurrent(record) &&
			record.id != skipPluginID {
			return true
		}
	}
	return false
}

// Compact asks registered compaction plugins in priority order to handle a local compaction turn.
func (h *Host) Compact(ctx context.Context, req pluginapi.CompactionRequest) (pluginapi.CompactionResponse, bool) {
	return h.CompactExcept(ctx, req, "")
}

// CompactExcept asks registered compaction plugins other than skipPluginID to handle a local compaction turn.
func (h *Host) CompactExcept(ctx context.Context, req pluginapi.CompactionRequest, skipPluginID string) (pluginapi.CompactionResponse, bool) {
	if h == nil {
		return pluginapi.CompactionResponse{}, false
	}
	skipPluginID = strings.TrimSpace(skipPluginID)
	for _, record := range h.activeRecords() {
		provider := record.plugin.Capabilities.CompactionProvider
		if provider == nil || h.isPluginFused(record.id) || !h.recordCurrent(record) || record.id == skipPluginID {
			continue
		}
		nextReq := cloneCompactionRequestFor(req, provider)
		nextReq.Plugin = clonePluginMetadata(record.meta)
		nextReq.PluginID = record.id
		attemptCtx, attemptNested := handlers.BeginNestedExecutionAttempt(ctx)
		resp, ok := h.callCompactionCompact(attemptCtx, record, provider, nextReq)
		if !ok || !resp.Handled {
			continue
		}
		normalized, valid := normalizeCompactionResponse(record.id, resp)
		if !valid {
			continue
		}
		handlers.RecordNestedExecutionAttemptOutcome(ctx, attemptNested())
		return normalized, true
	}
	return pluginapi.CompactionResponse{}, false
}

// SealCompaction asks registered compaction plugins in priority order to seal summary text into a capsule.
func (h *Host) SealCompaction(ctx context.Context, req pluginapi.CompactionSealRequest) (pluginapi.CompactionSealResponse, bool) {
	return h.SealCompactionExcept(ctx, req, "")
}

// SealCompactionExcept asks registered compaction plugins other than skipPluginID to seal summary text.
func (h *Host) SealCompactionExcept(ctx context.Context, req pluginapi.CompactionSealRequest, skipPluginID string) (pluginapi.CompactionSealResponse, bool) {
	if h == nil {
		return pluginapi.CompactionSealResponse{}, false
	}
	skipPluginID = strings.TrimSpace(skipPluginID)
	for _, record := range h.activeRecords() {
		provider := record.plugin.Capabilities.CompactionProvider
		if provider == nil || h.isPluginFused(record.id) || !h.recordCurrent(record) || record.id == skipPluginID {
			continue
		}
		nextReq := cloneCompactionSealRequest(req)
		nextReq.Plugin = clonePluginMetadata(record.meta)
		nextReq.PluginID = record.id
		resp, ok := h.callCompactionSeal(ctx, record, provider, nextReq)
		if !ok || !resp.Handled {
			continue
		}
		resp.EncryptedContent = strings.TrimSpace(resp.EncryptedContent)
		resp.ItemID = strings.TrimSpace(resp.ItemID)
		resp.ResponseID = strings.TrimSpace(resp.ResponseID)
		if resp.EncryptedContent == "" {
			log.WithField("plugin_id", record.id).Warn("pluginhost: compaction provider returned handled seal response with empty encrypted_content")
			continue
		}
		return resp, true
	}
	return pluginapi.CompactionSealResponse{}, false
}

// ExpandCompaction asks registered compaction plugins in priority order to recognize and expand a custom capsule.
func (h *Host) ExpandCompaction(ctx context.Context, req pluginapi.CompactionExpandRequest) (pluginapi.CompactionExpandResponse, bool) {
	return h.ExpandCompactionExcept(ctx, req, "")
}

// ExpandCompactionExcept asks registered compaction plugins other than skipPluginID to recognize and expand a custom capsule.
func (h *Host) ExpandCompactionExcept(ctx context.Context, req pluginapi.CompactionExpandRequest, skipPluginID string) (pluginapi.CompactionExpandResponse, bool) {
	if h == nil {
		return pluginapi.CompactionExpandResponse{}, false
	}
	skipPluginID = strings.TrimSpace(skipPluginID)
	for _, record := range h.activeRecords() {
		provider := record.plugin.Capabilities.CompactionProvider
		if provider == nil || h.isPluginFused(record.id) || !h.recordCurrent(record) || record.id == skipPluginID {
			continue
		}
		nextReq := cloneCompactionExpandRequestFor(req, provider)
		nextReq.Plugin = clonePluginMetadata(record.meta)
		nextReq.PluginID = record.id
		resp, ok := h.callCompactionExpand(ctx, record, provider, nextReq)
		if !ok || !resp.Handled {
			continue
		}
		normalized, valid := normalizeCompactionExpandResponse(record.id, resp)
		if !valid {
			continue
		}
		return normalized, true
	}
	return pluginapi.CompactionExpandResponse{}, false
}

func (h *Host) callCompactionCompact(ctx context.Context, record capabilityRecord, provider pluginapi.CompactionProvider, req pluginapi.CompactionRequest) (out pluginapi.CompactionResponse, ok bool) {
	if h == nil || provider == nil || h.isPluginFused(record.id) || !h.recordCurrent(record) {
		return pluginapi.CompactionResponse{}, false
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(record.id, "CompactionProvider.Compact", recovered)
			out = pluginapi.CompactionResponse{}
			ok = false
		}
	}()
	resp, errCompact := provider.Compact(ctx, req)
	if errCompact != nil {
		log.WithField("plugin_id", record.id).WithError(errCompact).Warn("pluginhost: compaction provider compact failed")
		return pluginapi.CompactionResponse{}, false
	}
	return resp, true
}

func (h *Host) callCompactionSeal(ctx context.Context, record capabilityRecord, provider pluginapi.CompactionProvider, req pluginapi.CompactionSealRequest) (out pluginapi.CompactionSealResponse, ok bool) {
	if h == nil || provider == nil || h.isPluginFused(record.id) || !h.recordCurrent(record) {
		return pluginapi.CompactionSealResponse{}, false
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(record.id, "CompactionProvider.SealCompaction", recovered)
			out = pluginapi.CompactionSealResponse{}
			ok = false
		}
	}()
	resp, errSeal := provider.SealCompaction(ctx, req)
	if errSeal != nil {
		log.WithField("plugin_id", record.id).WithError(errSeal).Warn("pluginhost: compaction provider seal failed")
		return pluginapi.CompactionSealResponse{}, false
	}
	return resp, true
}

func (h *Host) callCompactionExpand(ctx context.Context, record capabilityRecord, provider pluginapi.CompactionProvider, req pluginapi.CompactionExpandRequest) (out pluginapi.CompactionExpandResponse, ok bool) {
	if h == nil || provider == nil || h.isPluginFused(record.id) || !h.recordCurrent(record) {
		return pluginapi.CompactionExpandResponse{}, false
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePlugin(record.id, "CompactionProvider.ExpandCompaction", recovered)
			out = pluginapi.CompactionExpandResponse{}
			ok = false
		}
	}()
	resp, errExpand := provider.ExpandCompaction(ctx, req)
	if errExpand != nil {
		log.WithField("plugin_id", record.id).WithError(errExpand).Warn("pluginhost: compaction provider expand failed")
		return pluginapi.CompactionExpandResponse{}, false
	}
	return resp, true
}

func normalizeCompactionResponse(pluginID string, resp pluginapi.CompactionResponse) (pluginapi.CompactionResponse, bool) {
	if resp.Reject {
		if resp.RejectStatusCode < http.StatusBadRequest || resp.RejectStatusCode > 599 {
			resp.RejectStatusCode = http.StatusBadGateway
		}
		resp.RejectMessage = strings.TrimSpace(resp.RejectMessage)
		resp.Headers = nil
		resp.SummaryBody = nil
		resp.Usage = nil
		return resp, true
	}
	resp.SummaryPrompt = strings.TrimSpace(resp.SummaryPrompt)
	resp.EncryptedContent = strings.TrimSpace(resp.EncryptedContent)
	resp.ItemID = strings.TrimSpace(resp.ItemID)
	resp.ResponseID = strings.TrimSpace(resp.ResponseID)
	resp.Headers = cloneHeader(resp.Headers)
	if resp.Usage != nil {
		usageCopy := *resp.Usage
		resp.Usage = &usageCopy
	}
	if len(resp.SummaryBody) > 0 {
		trimmed := bytes.TrimSpace(bytes.Clone(resp.SummaryBody))
		if len(trimmed) > 0 && (!json.Valid(trimmed) || !ojson.ParseBytes(trimmed).IsObject()) {
			log.WithField("plugin_id", pluginID).Warn("pluginhost: compaction provider returned invalid summary_body JSON object")
			return pluginapi.CompactionResponse{}, false
		}
		resp.SummaryBody = trimmed
	}
	hasSummary := strings.TrimSpace(resp.Summary) != ""
	if !hasSummary {
		resp.Summary = ""
	}
	if resp.EncryptedContent == "" && !hasSummary && len(resp.SummaryBody) == 0 && resp.SummaryPrompt == "" {
		log.WithField("plugin_id", pluginID).Warn("pluginhost: compaction provider returned handled response with no action")
		return pluginapi.CompactionResponse{}, false
	}
	return resp, true
}

func normalizeCompactionExpandResponse(pluginID string, resp pluginapi.CompactionExpandResponse) (pluginapi.CompactionExpandResponse, bool) {
	if resp.Reject {
		if resp.RejectStatusCode < http.StatusBadRequest || resp.RejectStatusCode > 599 {
			resp.RejectStatusCode = http.StatusBadRequest
		}
		resp.RejectMessage = strings.TrimSpace(resp.RejectMessage)
		resp.ReplacementItems = nil
		return resp, true
	}
	if len(resp.ReplacementItems) > 0 {
		cleaned := make([]json.RawMessage, 0, len(resp.ReplacementItems))
		for _, raw := range resp.ReplacementItems {
			trimmed := bytes.TrimSpace(bytes.Clone(raw))
			if len(trimmed) == 0 || !json.Valid(trimmed) {
				log.WithField("plugin_id", pluginID).Warn("pluginhost: compaction provider returned invalid replacement item JSON")
				return pluginapi.CompactionExpandResponse{}, false
			}
			parsed := ojson.ParseBytes(trimmed)
			if !parsed.IsObject() {
				log.WithField("plugin_id", pluginID).Warn("pluginhost: compaction provider returned non-object replacement item")
				return pluginapi.CompactionExpandResponse{}, false
			}
			itemType := strings.TrimSpace(parsed.Get("type").String())
			if itemType == "compaction" || itemType == "compaction_trigger" {
				log.WithFields(log.Fields{"plugin_id": pluginID, "item_type": itemType}).Warn("pluginhost: compaction provider returned forbidden replacement item type")
				return pluginapi.CompactionExpandResponse{}, false
			}
			cleaned = append(cleaned, json.RawMessage(trimmed))
		}
		resp.ReplacementItems = cleaned
		return resp, true
	}
	if strings.TrimSpace(resp.Summary) == "" {
		log.WithField("plugin_id", pluginID).Warn("pluginhost: compaction provider returned handled expand response with no summary or replacement_items")
		return pluginapi.CompactionExpandResponse{}, false
	}
	return resp, true
}

func cloneCompactionRequest(req pluginapi.CompactionRequest) pluginapi.CompactionRequest {
	return cloneCompactionRequestFor(req, nil)
}
func cloneCompactionRequestFor(req pluginapi.CompactionRequest, c any) pluginapi.CompactionRequest {
	req.Headers = cloneHeader(req.Headers)
	req.Body = adapterBody(req.Body, c)
	req.Metadata = cloneInterceptorMetadata(req.Metadata)
	return req
}

func cloneCompactionSealRequest(req pluginapi.CompactionSealRequest) pluginapi.CompactionSealRequest {
	req.Metadata = cloneInterceptorMetadata(req.Metadata)
	return req
}

func cloneCompactionExpandRequest(req pluginapi.CompactionExpandRequest) pluginapi.CompactionExpandRequest {
	return cloneCompactionExpandRequestFor(req, nil)
}
func cloneCompactionExpandRequestFor(req pluginapi.CompactionExpandRequest, c any) pluginapi.CompactionExpandRequest {
	req.RawItem = adapterBody(req.RawItem, c)
	req.Metadata = cloneInterceptorMetadata(req.Metadata)
	return req
}
