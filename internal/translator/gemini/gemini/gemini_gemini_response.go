package gemini

import (
	"bytes"
	"context"
	"strings"

	"github.com/MoeForge/moego/ojson"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
)

var (
	geminiFinishReasonMarker      = []byte(`"finishReason"`)
	geminiFinishReasonSnakeMarker = []byte(`"finish_reason"`)
	geminiUsageMetaMarker         = []byte(`"usageMetadata"`)
	geminiUsageMetaSnakeMarker    = []byte(`"usage_metadata"`)
	geminiCPAUsageMetaMarker      = []byte(`"cpaUsageMetadata"`)
	geminiCPAUsageMetaSnakeMarker = []byte(`"cpa_usage_metadata"`)
)

type passthroughGeminiStreamParams struct {
	SawFinishReason bool
	EmittedUsage    bool
	ModelVersion    string
	ResponseID      string
	PendingUsage    []byte
}

func firstGeminiString(rawJSON []byte, keys ...string) string {
	for _, key := range keys {
		if v := ojson.GetBytesNoCopy(rawJSON, key); v.Type == ojson.String && v.String() != "" {
			return strings.Clone(v.String())
		}
	}
	return ""
}

func (p *passthroughGeminiStreamParams) observe(rawJSON []byte) {
	if !p.SawFinishReason && (bytes.Contains(rawJSON, geminiFinishReasonMarker) || bytes.Contains(rawJSON, geminiFinishReasonSnakeMarker)) {
		if _, ok := translatorcommon.AntigravityTerminalFinishReason(rawJSON); ok {
			p.SawFinishReason = true
		}
	}
	if p.ModelVersion == "" {
		p.ModelVersion = firstGeminiString(rawJSON, "modelVersion", "model_version")
	}
	if p.ResponseID == "" {
		p.ResponseID = firstGeminiString(rawJSON, "responseId", "response_id")
	}
	if bytes.Contains(rawJSON, geminiUsageMetaMarker) || bytes.Contains(rawJSON, geminiUsageMetaSnakeMarker) {
		for _, key := range []string{"usageMetadata", "usage_metadata"} {
			if usage := ojson.GetBytesNoCopy(rawJSON, key); usage.IsObject() {
				p.EmittedUsage = true
				p.PendingUsage = nil
				return
			}
		}
	}
	if !p.EmittedUsage && (bytes.Contains(rawJSON, geminiCPAUsageMetaMarker) || bytes.Contains(rawJSON, geminiCPAUsageMetaSnakeMarker)) {
		for _, key := range []string{"cpaUsageMetadata", "cpa_usage_metadata"} {
			if usage := ojson.GetBytesNoCopy(rawJSON, key); usage.IsObject() && ojson.Valid(usage.Raw) {
				p.PendingUsage = append(p.PendingUsage[:0], usage.Raw...)
				return
			}
		}
	}
}

func (p *passthroughGeminiStreamParams) trailingUsageChunk() []byte {
	doc := ojson.NewDocString(`{}`)
	_ = doc.SetRawBytes("usageMetadata", p.PendingUsage)
	if p.ModelVersion != "" {
		_ = doc.Set("modelVersion", p.ModelVersion)
	}
	if p.ResponseID != "" {
		_ = doc.Set("responseId", p.ResponseID)
	}
	return doc.Bytes()
}

// PassthroughGeminiResponseStream forwards Gemini responses unchanged while
// restoring filter-renamed cpaUsageMetadata on clean SSE EOF if upstream
// omitted usageMetadata on the terminal finishReason chunk.
func PassthroughGeminiResponseStream(ctx context.Context, _ string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) [][]byte {
	if bytes.HasPrefix(rawJSON, []byte("data:")) {
		rawJSON = bytes.TrimSpace(rawJSON[5:])
	}

	var state *passthroughGeminiStreamParams
	if param != nil {
		if *param == nil {
			*param = &passthroughGeminiStreamParams{}
		}
		if s, ok := (*param).(*passthroughGeminiStreamParams); ok {
			state = s
		}
	}

	if bytes.Equal(rawJSON, []byte("[DONE]")) {
		if state == nil || !state.SawFinishReason || state.EmittedUsage || len(state.PendingUsage) == 0 {
			return [][]byte{}
		}
		if ctx != nil {
			if alt, ok := ctx.Value("alt").(string); ok && alt != "" {
				return [][]byte{}
			}
		}
		state.EmittedUsage = true
		return [][]byte{state.trailingUsageChunk()}
	}

	if state != nil {
		state.observe(rawJSON)
	}

	return [][]byte{rawJSON}
}

// PassthroughGeminiResponseNonStream forwards Gemini responses unchanged.
func PassthroughGeminiResponseNonStream(_ context.Context, _ string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, _ *any) []byte {
	return rawJSON
}

func GeminiTokenCount(ctx context.Context, count int64) []byte {
	return translatorcommon.GeminiTokenCountJSON(count)
}
