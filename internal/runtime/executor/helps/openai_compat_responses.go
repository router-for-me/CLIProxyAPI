package helps

import (
	"bytes"
	"context"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// OpenAICompatRoute keeps the upstream wire format and HTTP endpoint together.
type OpenAICompatRoute struct {
	Format             sdktranslator.Format
	Endpoint           string
	NativeResponses    bool
	IsCompat           bool
	unrestrictedEffort bool
}

// ResolveOpenAICompatRoute only opts in ordinary Responses-to-Responses requests.
func ResolveOpenAICompatRoute(compat *config.OpenAICompatibility, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, stream bool) OpenAICompatRoute {
	if !stream && opts.Alt == "responses/compact" {
		return OpenAICompatRoute{Format: sdktranslator.FormatOpenAIResponse, Endpoint: "/responses/compact"}
	}
	if compat != nil && opts.Alt == "" && opts.SourceFormat == sdktranslator.FormatOpenAIResponse &&
		cliproxyexecutor.ResponseFormatOrSource(opts) == sdktranslator.FormatOpenAIResponse {
		routed := strings.TrimSpace(opts.RoutedModel)
		if routed == "" {
			// Direct executor calls can bypass the auth manager.
			routed = PayloadRequestedModel(opts, req.Model)
		}
		model := openAICompatResponsesModel(compat.Models, req.Model, cliproxyauth.RewriteModelForAuth(routed, auth))
		if model != nil && model.NativeResponses {
			return OpenAICompatRoute{
				Format:             sdktranslator.FormatOpenAIResponse,
				Endpoint:           "/responses",
				NativeResponses:    true,
				IsCompat:           model.IsCompat,
				unrestrictedEffort: model.Thinking == nil && !thinking.HasThinkingSuffix(req.Model),
			}
		}
	}
	return OpenAICompatRoute{Format: sdktranslator.FormatOpenAI, Endpoint: "/chat/completions"}
}

// ApplyThinking keeps configuration updates and summary handling in the canonical pipeline.
func (r OpenAICompatRoute) ApplyThinking(ctx context.Context, doc *ojson.Doc, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, provider string, updatesChanged bool) error {
	from, to := opts.SourceFormat.String(), r.Format.String()
	if !r.unrestrictedEffort {
		return ApplyRequestThinkingDocContext(ctx, doc, req, opts, from, to, provider, updatesChanged)
	}
	// The implicit Chat effort levels are not a capability declaration for
	// Responses. Keep the selected model's other capabilities local to this attempt.
	info, resolved := cliproxyauth.ResolvedModelInfo(req)
	if !resolved {
		info = registry.LookupModelInfo(thinking.ParseSuffix(req.Model).ModelName, provider)
	}
	if info != nil {
		local := *info
		local.UserDefined = true
		local.Thinking = nil
		info = &local
	}
	summary := translatedRequestSummaryConfigDoc(sdktranslator.Default(), doc, req.Payload, ApplyPatchOriginalRequest(req, opts), req.Model, from, to)
	return thinking.ApplyThinkingWithModelInfoAndSummaryDocContext(ctx, doc, req.Payload, req.Model, from, to, provider, info, summary, updatesChanged)
}

// A pool can map one alias to several upstream models or expose the same
// upstream under different aliases. Match both sides of the selected route.
func openAICompatResponsesModel(models []config.OpenAICompatibilityModel, upstream, requested string) *config.OpenAICompatibilityModel {
	upstream = strings.TrimSpace(upstream)
	base := normalizeOpenAICompatibilityModelName(upstream)
	route := normalizeOpenAICompatibilityModelName(requested)
	var fallback *config.OpenAICompatibilityModel
	for _, candidate := range []string{upstream, base} {
		if candidate == "" {
			continue
		}
		var aliasMatch *config.OpenAICompatibilityModel
		for i := range models {
			m := &models[i]
			name, alias := strings.TrimSpace(m.Name), strings.TrimSpace(m.Alias)
			if name == "" {
				name = alias
			}
			if !strings.EqualFold(name, candidate) {
				continue
			}
			if alias == "" {
				alias = name
			}
			if strings.EqualFold(alias, requested) {
				return m
			}
			if aliasMatch == nil && strings.EqualFold(alias, route) {
				aliasMatch = m
			}
			if fallback == nil {
				fallback = m
			}
		}
		if aliasMatch != nil {
			return aliasMatch
		}
		if upstream == base {
			break
		}
	}
	return fallback
}

// OpenAICompatResponsesFrame emits one SSE frame after joining its data lines.
// Compact multiline JSON so no continuation line loses its data prefix.
func OpenAICompatResponsesFrame(event string, data []byte) ([]byte, error) {
	if bytes.IndexByte(data, '\n') >= 0 {
		var buf bytes.Buffer
		if err := json.Compact(&buf, data); err != nil {
			return nil, err
		}
		data = buf.Bytes()
	}
	if event == "" {
		return append(append([]byte("data: "), data...), '\n', '\n'), nil
	}
	return translatorcommon.SSEEventData(event, data), nil
}
