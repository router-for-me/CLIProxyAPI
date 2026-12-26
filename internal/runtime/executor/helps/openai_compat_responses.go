package helps

import (
	"bytes"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// OpenAICompatRoute keeps the upstream wire format and HTTP endpoint together.
type OpenAICompatRoute struct {
	Format            sdktranslator.Format
	Endpoint          string
	NativeResponses   bool
	PreserveReasoning bool
}

// ResolveOpenAICompatRoute only opts in ordinary Responses-to-Responses requests.
func ResolveOpenAICompatRoute(compat *config.OpenAICompatibility, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, stream bool) OpenAICompatRoute {
	if !stream && opts.Alt == "responses/compact" {
		return OpenAICompatRoute{Format: sdktranslator.FormatOpenAIResponse, Endpoint: "/responses/compact"}
	}
	if compat != nil && opts.Alt == "" && opts.SourceFormat == sdktranslator.FormatOpenAIResponse &&
		cliproxyexecutor.ResponseFormatOrSource(opts) == sdktranslator.FormatOpenAIResponse {
		requested := cliproxyauth.RewriteModelForAuth(PayloadRequestedModel(opts, req.Model), auth)
		model := openAICompatResponsesModel(compat.Models, req.Model, requested)
		if model != nil && model.NativeResponses {
			return OpenAICompatRoute{
				Format:          sdktranslator.FormatOpenAIResponse,
				Endpoint:        "/responses",
				NativeResponses: true,
				// Do not clamp native efforts to the implicit Chat defaults.
				PreserveReasoning: model.Thinking == nil && !thinking.HasThinkingSuffix(req.Model),
			}
		}
	}
	return OpenAICompatRoute{Format: sdktranslator.FormatOpenAI, Endpoint: "/chat/completions"}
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
