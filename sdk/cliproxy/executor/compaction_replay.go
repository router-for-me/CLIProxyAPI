package executor

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"sync"

	"github.com/MoeForge/moego/ojson"
)

// CompactionHookError is an explicit request-scoped plugin rejection.
type CompactionHookError struct {
	Code    int
	Message string
}

func (e *CompactionHookError) Error() string {
	if e == nil {
		return "compaction rejected by plugin"
	}
	if strings.TrimSpace(e.Message) != "" {
		return e.Message
	}
	return fmt.Sprintf("compaction rejected with status %d", e.StatusCode())
}
func (e *CompactionHookError) StatusCode() int {
	if e == nil || e.Code < 400 || e.Code > 599 {
		return http.StatusBadRequest
	}
	return e.Code
}
func (*CompactionHookError) IsRequestScoped() bool { return true }
func (*CompactionHookError) IsRequestStop() bool   { return true }

// ValidateCompactionExpandHookResponse shares the replay contract between
// capability discovery and expansion. Unhandled items remain unsupported.
func ValidateCompactionExpandHookResponse(resp CompactionExpandHookResponse) (bool, error) {
	if !resp.Handled {
		return false, nil
	}
	if resp.Reject {
		return false, &CompactionHookError{Code: resp.RejectStatusCode, Message: resp.RejectMessage}
	}
	invalid := func(message string) (bool, error) {
		return false, &CompactionHookError{Code: http.StatusBadRequest, Message: message}
	}
	if len(resp.ReplacementItems) > 0 {
		for _, raw := range resp.ReplacementItems {
			trimmed := bytes.TrimSpace(raw)
			if len(trimmed) == 0 || !ojson.ValidBytes(trimmed) {
				return invalid("plugin compaction expansion returned invalid JSON item")
			}
			item := ojson.ParseBytes(trimmed)
			if !item.IsObject() {
				return invalid("plugin compaction expansion item must be a JSON object")
			}
			switch strings.TrimSpace(item.Get("type").String()) {
			case "compaction", "compaction_trigger":
				return invalid("plugin compaction expansion returned a recursive compaction item")
			}
		}
		return true, nil
	}
	if strings.TrimSpace(resp.Summary) == "" {
		return invalid("plugin compaction expansion returned no replay content")
	}
	return true, nil
}

type compactionExpandKey struct{ provider, model, baseModel, requestedModel, itemID, content, raw, callerScope, session string }
type compactionExpandEntry struct {
	ready    chan struct{}
	response CompactionExpandHookResponse
}

// MemoizeCompactionHooks creates a request-owned hook set. Never reuse it across
// requests: it binds the same plugin chain to preflight and executor expansion.
func MemoizeCompactionHooks(hooks *CompactionHooks) *CompactionHooks {
	if hooks == nil || hooks.Expand == nil {
		return hooks
	}
	out := *hooks
	expand := hooks.Expand
	var mu sync.Mutex
	entries := make(map[compactionExpandKey]*compactionExpandEntry)
	out.Expand = func(ctx context.Context, req CompactionExpandHookRequest) CompactionExpandHookResponse {
		if ctx == nil {
			ctx = context.Background()
		}
		caller, _ := req.Metadata[CallerScopeMetadataKey].(string)
		session, _ := req.Metadata[ExecutionSessionMetadataKey].(string)
		key := compactionExpandKey{req.Provider, req.Model, req.BaseModel, req.RequestedModel, req.ItemID, req.EncryptedContent, string(req.RawItem), caller, session}
		mu.Lock()
		entry, exists := entries[key]
		if !exists {
			entry = &compactionExpandEntry{ready: make(chan struct{})}
			entries[key] = entry
		}
		mu.Unlock()
		if exists {
			select {
			case <-entry.ready:
				return cloneCompactionExpandResponse(entry.response)
			case <-ctx.Done():
				return CompactionExpandHookResponse{Handled: true, Reject: true, RejectStatusCode: 499, RejectMessage: "compaction replay canceled"}
			}
		}
		req.RawItem = bytes.Clone(req.RawItem)
		req.Metadata = maps.Clone(req.Metadata)
		// Always release waiters, including when a caller-owned hook panics.
		defer close(entry.ready)
		entry.response = cloneCompactionExpandResponse(expand(ctx, req))
		return cloneCompactionExpandResponse(entry.response)
	}
	return &out
}

func cloneCompactionExpandResponse(resp CompactionExpandHookResponse) CompactionExpandHookResponse {
	if resp.ReplacementItems != nil {
		items := make([][]byte, len(resp.ReplacementItems))
		for i, raw := range resp.ReplacementItems {
			items[i] = bytes.Clone(raw)
		}
		resp.ReplacementItems = items
	}
	return resp
}
