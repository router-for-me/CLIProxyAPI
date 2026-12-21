package helps

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	opencodeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/opencode"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// OpenCodeTranslationRegistry selects the standard Responses registry for
// FormatOpenAIResponse upstreams and the default registry everywhere else.
func OpenCodeTranslationRegistry(client, upstream sdktranslator.Format) *sdktranslator.Registry {
	if registry := StandardResponsesTranslationRegistry(client, upstream); registry != nil {
		return registry
	}
	return sdktranslator.Default()
}

// TranslateOpenCodeRequestPair translates the untouched baseline and working payloads
// through the selected registry without mutating provider payload semantics.
func TranslateOpenCodeRequestPair(
	ctx context.Context,
	registry *sdktranslator.Registry,
	from, to sdktranslator.Format,
	model string,
	originalPayload, requestPayload []byte,
	stream bool,
) (original, working []byte, updatesChanged bool, err error) {
	if registry == nil {
		registry = sdktranslator.Default()
	}
	return translateRequestPair(originalPayload, requestPayload, func(body []byte) ([]byte, bool, error) {
		env := registry.TranslateRequestEnvelope(ctx, from, to, sdktranslator.RequestEnvelope{
			Format: from,
			Model:  model,
			Body:   body,
			Stream: stream,
		})
		return env.Body, env.ConfigurationUpdatesChanged, env.Err
	})
}

// ActiveOpenCodeCatalog resolves a credential's current catalog, using the
// static fallback only before first discovery.
func ActiveOpenCodeCatalog(auth *cliproxyauth.Auth, now time.Time) *opencodeauth.Catalog {
	if auth == nil || auth.Disabled || auth.Status == cliproxyauth.StatusDisabled {
		return nil
	}
	server, errServer := sdkauth.ResolveOpenCodeServer(auth)
	if errServer != nil {
		return nil
	}
	if auth.OpenCodeCatalog != nil {
		catalog, ok := auth.OpenCodeCatalog.(*opencodeauth.Catalog)
		if !ok || catalog == nil {
			return nil
		}
		return catalog.Active(now)
	}
	if !auth.HasValidAccessToken(now) {
		return nil
	}
	if token := sdkauth.OpenCodeAccessToken(auth); token == "" || (auth.RejectedAccessToken != "" && auth.RejectedAccessToken == token) {
		return nil
	}
	if server != opencodeauth.DefaultConsoleServer {
		return nil
	}
	return opencodeauth.FallbackCatalog()
}

// OpenCodeSessionHeaders copies OpenCode session affinity headers from client headers.
func OpenCodeSessionHeaders(source http.Header) http.Header {
	if len(source) == 0 {
		return nil
	}
	names := []string{"x-opencode-session", "x-opencode-session-id", "x-session-affinity"}
	out := make(http.Header)
	for _, name := range names {
		if value := strings.TrimSpace(headerValueCaseInsensitive(source, name)); value != "" {
			out[http.CanonicalHeaderKey(name)] = []string{value}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// SetOpenCodeInferenceHeaders applies route headers, honest identity, organization,
// session affinity, and the wire-format credential header to an inference request.
func SetOpenCodeInferenceHeaders(header http.Header, token, orgID string, route opencodeauth.Route, sourceHeaders http.Header, stream bool) {
	if header == nil {
		return
	}
	for key, value := range route.Headers {
		if opencodeauth.IsSensitiveHeader(key) {
			continue
		}
		header.Set(key, value)
	}
	header.Set("Content-Type", "application/json")
	header.Set("User-Agent", opencodeauth.UserAgent)
	header.Set("x-opencode-org-id", strings.TrimSpace(orgID))
	if stream {
		header.Set("Accept", "text/event-stream")
		header.Set("Cache-Control", "no-cache")
	} else {
		header.Set("Accept", "application/json")
	}
	for key, values := range OpenCodeSessionHeaders(sourceHeaders) {
		for _, value := range values {
			header.Set(key, value)
		}
	}
	switch route.Format {
	case sdktranslator.FormatClaude:
		header.Del("Authorization")
		header.Del("x-goog-api-key")
		header.Set("x-api-key", token)
		header.Set("anthropic-version", "2023-06-01")
	case sdktranslator.FormatGemini:
		header.Del("Authorization")
		header.Del("x-api-key")
		header.Set("x-goog-api-key", token)
	default:
		header.Del("x-api-key")
		header.Del("x-goog-api-key")
		header.Set("Authorization", "Bearer "+token)
	}
}

// OpenCodeRouteURL builds the validated upstream inference URL for a route.
func OpenCodeRouteURL(route opencodeauth.Route, stream bool) (string, error) {
	base, errBase := opencodeauth.ValidateEndpointURL(route.BaseURL)
	if errBase != nil {
		return "", errBase
	}
	base = strings.TrimRight(base, "/")
	switch route.Format {
	case sdktranslator.FormatOpenAI:
		return base + "/chat/completions", nil
	case sdktranslator.FormatOpenAIResponse:
		return base + "/responses", nil
	case sdktranslator.FormatClaude:
		return base + "/messages", nil
	case sdktranslator.FormatGemini:
		if stream {
			return base + "/models/" + route.ModelID + ":streamGenerateContent?alt=sse", nil
		}
		return base + "/models/" + route.ModelID + ":generateContent", nil
	default:
		return "", opencodeauth.ErrUnsupportedWireFormat
	}
}

// TranslateOpenCodeResponseStream translates one upstream SSE data frame into downstream chunks.
func TranslateOpenCodeResponseStream(
	ctx context.Context,
	registry *sdktranslator.Registry,
	upstream, downstream sdktranslator.Format,
	model string,
	originalRequest, requestBody []byte,
	eventName string,
	payload []byte,
	param *any,
) [][]byte {
	if registry == nil {
		registry = sdktranslator.Default()
	}
	var streamLine []byte
	if upstream == sdktranslator.FormatGemini {
		streamLine = payload
	} else {
		streamLine = append([]byte("data: "), payload...)
	}
	if upstream == downstream {
		switch downstream {
		case sdktranslator.FormatClaude, sdktranslator.FormatOpenAIResponse:
			if strings.TrimSpace(eventName) == "" {
				eventName = strings.TrimSpace(ojson.GetBytesNoCopy(payload, "type").String())
			}
			if eventName == "" {
				eventName = "message"
			}
			return [][]byte{common.SSEEventData(eventName, payload)}
		}
	}
	return registry.TranslateStream(ctx, upstream, downstream, model, originalRequest, requestBody, streamLine, param)
}
