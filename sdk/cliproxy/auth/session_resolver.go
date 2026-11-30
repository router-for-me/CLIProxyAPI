package auth

import (
	"context"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
)

// ExplicitRequestSessionID returns a conversation identity suitable for
// provider state. Affinity hashes and user or cache identifiers can be shared
// by unrelated conversations and must not admit access to that state.
func ExplicitRequestSessionID(headers http.Header, payload []byte, metadata map[string]any) string {
	if info, ok := cliproxysession.ExtractSessionInfo(headers, payload, metadata); ok && info.ClientType != "lcp" {
		if !strings.HasPrefix(info.SessionID, "user:") && !strings.HasPrefix(info.SessionID, "pck:") && !strings.HasPrefix(info.SessionID, "clientreq:") {
			return info.SessionID
		}
		if id := extractConversationAlias(payload); id != "" {
			return cliproxysession.BoundSessionIdentity(id)
		}
		if id := cliproxysession.NormalizeExplicitID(headers.Get("X-Client-Session-Id")); id != "" {
			return "header:" + id
		}
		return ""
	}
	if id := cliproxysession.NormalizeExplicitID(headers.Get("X-Client-Session-Id")); id != "" {
		return "header:" + id
	}
	id, _ := metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey].(string)
	lcp, _ := metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey].(string)
	if id == lcp || strings.HasPrefix(id, "derived:") || strings.HasPrefix(id, "ctx:v1:") || strings.HasPrefix(id, "lcp:") || strings.HasPrefix(id, "msg:") {
		return ""
	}
	return cliproxysession.BoundSessionIdentity(id)
}

func init() {
	util.SessionIDResolver = func(ctx context.Context, clientHeaders http.Header) string {
		if ctx != nil {
			if id := util.SessionIDFromContext(ctx); id != "" {
				return id
			}
			if util.HasExplicitSessionID(ctx) {
				return ""
			}
			if meta := logging.GetClientRequestMetadata(ctx); meta.SessionID != "" {
				return meta.SessionID
			}
			if ginCtx, ok := ctx.Value("gin").(*gin.Context); ok && ginCtx != nil && ginCtx.Request != nil {
				if util.HasExplicitSessionID(ginCtx.Request.Context()) {
					return ""
				}
				if meta := logging.GetClientRequestMetadata(ginCtx.Request.Context()); meta.SessionID != "" {
					return meta.SessionID
				}
				if clientHeaders == nil {
					clientHeaders = ginCtx.Request.Header
				}
			} else if ginCtx, ok := ctx.(*gin.Context); ok && ginCtx != nil && ginCtx.Request != nil {
				if util.HasExplicitSessionID(ginCtx.Request.Context()) {
					return ""
				}
				if meta := logging.GetClientRequestMetadata(ginCtx.Request.Context()); meta.SessionID != "" {
					return meta.SessionID
				}
				if clientHeaders == nil {
					clientHeaders = ginCtx.Request.Header
				}
			}
		}
		if clientHeaders != nil {
			if canonical := CanonicalSessionID(clientHeaders, nil, nil); canonical != "" {
				return canonical
			}
		}
		return ""
	}
}
