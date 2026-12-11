package executor

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityConvertStreamChunksToNonStream_PreservesGroundingMetadataWhenTrailingChunkEmpty(t *testing.T) {
	for _, tc := range []struct {
		name     string
		trailing string
	}{
		{
			name:     "compact empty object",
			trailing: `{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"STOP","groundingMetadata":{}}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":5,"totalTokenCount":17}}}`,
		},
		{
			name:     "whitespace empty object",
			trailing: `{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"STOP","groundingMetadata":{ }}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":5,"totalTokenCount":17}}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec := &AntigravityExecutor{}
			chunks := [][]byte{
				[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"Search result answer."}]},"groundingMetadata":{"webSearchQueries":["cli proxy api"],"groundingChunks":[{"web":{"uri":"https://example.com","title":"Example"}}],"groundingSupports":[{"segment":{"startIndex":0,"endIndex":6},"groundingChunkIndices":[0]}]}}],"modelVersion":"gemini-3-pro","responseId":"resp-ground-empty-trailing"}}`),
				[]byte(tc.trailing),
			}

			out := exec.convertStreamChunksToNonStream(chunks)
			grounding := ojson.GetBytes(out, "response.candidates.0.groundingMetadata")
			if got := grounding.Get("webSearchQueries.0").String(); got != "cli proxy api" {
				t.Fatalf("expected webSearchQueries.0 = %q, got %q (raw=%s)", "cli proxy api", got, grounding.Raw)
			}
			if got := grounding.Get("groundingChunks.0.web.uri").String(); got != "https://example.com" {
				t.Fatalf("expected groundingChunks.0.web.uri = %q, got %q (raw=%s)", "https://example.com", got, grounding.Raw)
			}
			if got := grounding.Get("groundingSupports.0.groundingChunkIndices.0").Raw; got != "0" {
				t.Fatalf("expected groundingSupports.0.groundingChunkIndices.0 = 0, got %q (raw=%s)", got, grounding.Raw)
			}
		})
	}
}

func TestAntigravityConvertStreamChunksToNonStream_PreservesEarlierEmptyGroundingMetadataWhenTrailingChunkOmitted(t *testing.T) {
	exec := &AntigravityExecutor{}
	chunks := [][]byte{
		[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"Plain answer."}]},"groundingMetadata":{}}],"modelVersion":"gemini-3-pro","responseId":"resp-ground-early-empty"}}`),
		[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":3,"totalTokenCount":13}}}`),
	}

	out := exec.convertStreamChunksToNonStream(chunks)
	grounding := ojson.GetBytes(out, "response.candidates.0.groundingMetadata")
	if !grounding.Exists() || grounding.Raw != "{}" {
		t.Fatalf("expected groundingMetadata = {}, got exists=%v raw=%q", grounding.Exists(), grounding.Raw)
	}
}

func TestAntigravityConvertStreamChunksToNonStream_UsesLatestNonEmptyGroundingMetadata(t *testing.T) {
	exec := &AntigravityExecutor{}
	chunks := [][]byte{
		[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"First "}]},"groundingMetadata":{"webSearchQueries":["initial query"],"groundingChunks":[{"web":{"uri":"https://first.example","title":"First"}}]}}],"modelVersion":"gemini-3-pro","responseId":"resp-ground-latest"}}`),
		[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"Second"}]},"groundingMetadata":{"webSearchQueries":["cli proxy api"],"groundingChunks":[{"web":{"uri":"https://latest.example","title":"Latest"}}]}}],"modelVersion":"gemini-3-pro","responseId":"resp-ground-latest"}}`),
		[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"STOP","groundingMetadata":{}}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":5,"totalTokenCount":17}}}`),
	}

	out := exec.convertStreamChunksToNonStream(chunks)
	grounding := ojson.GetBytes(out, "response.candidates.0.groundingMetadata")
	if got := grounding.Get("webSearchQueries.0").String(); got != "cli proxy api" {
		t.Fatalf("expected webSearchQueries.0 = %q, got %q (raw=%s)", "cli proxy api", got, grounding.Raw)
	}
	if got := grounding.Get("groundingChunks.0.web.uri").String(); got != "https://latest.example" {
		t.Fatalf("expected groundingChunks.0.web.uri = %q, got %q (raw=%s)", "https://latest.example", got, grounding.Raw)
	}
}

func TestAntigravityConvertStreamChunksToNonStream_PreservesEmptyGroundingMetadataWhenNoNonEmptySeen(t *testing.T) {
	exec := &AntigravityExecutor{}
	chunks := [][]byte{
		[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"Plain answer."}]}}],"modelVersion":"gemini-3-pro","responseId":"resp-ground-only-empty"}}`),
		[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"STOP","groundingMetadata":{}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":3,"totalTokenCount":13}}}`),
	}

	out := exec.convertStreamChunksToNonStream(chunks)
	grounding := ojson.GetBytes(out, "response.candidates.0.groundingMetadata")
	if !grounding.Exists() || grounding.Raw != "{}" {
		t.Fatalf("expected groundingMetadata = {}, got exists=%v raw=%q", grounding.Exists(), grounding.Raw)
	}
}

func TestAntigravityExecutorResolveWebSearchGroundingURLsUsesAuthenticatedRewriteURI(t *testing.T) {
	const (
		redirectURL = "https://vertexaisearch.cloud.google.com/grounding-api-redirect/exec-e2e-token"
		resolvedURL = "https://resolved.example.com/antigravity-grounding"
		baseURL     = "https://daily-cloudcode-pa.googleapis.com"
		accessToken = "ya29.exec-grounding-token"
	)

	var rewriteCalls atomic.Int32
	var sawAuth, sawUA, sawPath, sawOriginalURI string
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost && req.URL.Path == helps.AntigravityRewriteURIPath {
			rewriteCalls.Add(1)
			body, _ := io.ReadAll(req.Body)
			sawAuth = req.Header.Get("Authorization")
			sawUA = req.Header.Get("User-Agent")
			sawPath = req.URL.Path
			sawOriginalURI = ojson.GetBytesNoCopy(body, "originalUri").String()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"redirectUri":"` + resolvedURL + `"}`)),
			}, nil
		}
		t.Errorf("unexpected upstream request: %s %s", req.Method, req.URL.String())
		return nil, http.ErrAbortHandler
	}))

	exec := NewAntigravityExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{ID: "auth-grounding-e2e", Provider: "antigravity"}
	originalReq := []byte(`{"model":"gemini-4-carbon-high","tools":[{"type":"web_search_20250305","name":"web_search"}]}`)
	translatedReq := []byte(`{"request":{"tools":[{"googleSearch":{}}]}}`)
	upstreamResp := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"Cited answer"}]},"groundingMetadata":{"groundingChunks":[{"web":{"uri":"` + redirectURL + `","title":"Example"}}]}}]}}`)

	out := exec.resolveWebSearchGroundingURLs(ctx, auth, baseURL, accessToken, sdktranslator.FormatClaude, originalReq, translatedReq, upstreamResp)
	if got := rewriteCalls.Load(); got != 1 {
		t.Fatalf("rewriteUri calls = %d, want 1", got)
	}
	if sawPath != helps.AntigravityRewriteURIPath {
		t.Fatalf("path = %q, want %q", sawPath, helps.AntigravityRewriteURIPath)
	}
	if sawAuth != "Bearer "+accessToken {
		t.Fatalf("Authorization = %q, want Bearer %s", sawAuth, accessToken)
	}
	if !strings.HasPrefix(sawUA, "antigravity/") {
		t.Fatalf("User-Agent = %q, want antigravity/...", sawUA)
	}
	if sawOriginalURI != redirectURL {
		t.Fatalf("originalUri = %q, want %q", sawOriginalURI, redirectURL)
	}
	if got := ojson.GetBytes(out, "response.candidates.0.groundingMetadata.groundingChunks.0.web.uri").String(); got != resolvedURL {
		t.Fatalf("resolved uri = %q, want %q", got, resolvedURL)
	}
}

func TestAntigravityBuildRequestPreservesNewV1InternalSchemaFields(t *testing.T) {
	exec := NewAntigravityExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "auth-schema-fields",
		Provider: "antigravity",
		Metadata: map[string]any{"project_id": "proj-schema"},
	}
	body := []byte(`{
		"request": {
			"contents": [{
				"role": "model",
				"parts": [
					{"thought": true, "rawThought": true, "text": "raw trace"},
					{"thought": true, "rawThought": false, "text": "summary"}
				]
			}],
			"generationConfig": {
				"thinkingConfig": {
					"includeThoughts": true,
					"includeRawThoughts": true,
					"enableThinking": true,
					"thinkingLevel": "HIGH"
				}
			},
			"implicitCacheConfig": {"enabled": true},
			"preambleConfig": {"mode": "SHARED"}
		}
	}`)
	doc := ojson.NewDoc(body)
	_, payload, errReq := exec.buildRequestForModelDoc(context.Background(), auth, "ya29.token", cliproxyauth.AntigravityModelSelection{ID: "gemini-4-carbon-high"}, doc, true, "", "https://daily-cloudcode-pa.googleapis.com", "sess-schema")
	if errReq != nil {
		t.Fatalf("buildRequestForModelDoc error: %v", errReq)
	}
	if !ojson.GetBytes(payload, "request.generationConfig.thinkingConfig.includeRawThoughts").Bool() {
		t.Fatalf("includeRawThoughts stripped from outbound payload: %s", payload)
	}
	if !ojson.GetBytes(payload, "request.generationConfig.thinkingConfig.enableThinking").Bool() {
		t.Fatalf("enableThinking stripped from outbound payload: %s", payload)
	}
	rawThoughtTrue := ojson.GetBytes(payload, "request.contents.0.parts.0.rawThought")
	if !rawThoughtTrue.Exists() || rawThoughtTrue.Type != ojson.True {
		t.Fatalf("parts.0.rawThought = exists:%v type:%v raw:%q, want boolean true; payload=%s", rawThoughtTrue.Exists(), rawThoughtTrue.Type, rawThoughtTrue.Raw, payload)
	}
	rawThoughtFalse := ojson.GetBytes(payload, "request.contents.0.parts.1.rawThought")
	if !rawThoughtFalse.Exists() || rawThoughtFalse.Type != ojson.False {
		t.Fatalf("parts.1.rawThought = exists:%v type:%v raw:%q, want explicit boolean false; payload=%s", rawThoughtFalse.Exists(), rawThoughtFalse.Type, rawThoughtFalse.Raw, payload)
	}
	if !ojson.GetBytes(payload, "request.implicitCacheConfig.enabled").Bool() {
		t.Fatalf("implicitCacheConfig stripped from outbound payload: %s", payload)
	}
	if got := ojson.GetBytes(payload, "request.preambleConfig.mode").String(); got != "SHARED" {
		t.Fatalf("preambleConfig stripped from outbound payload: %s", payload)
	}
}

func TestAntigravityAggregatePreservesCandidateWithTrailingUsage(t *testing.T) {
	executor := NewAntigravityExecutor(nil)
	result := executor.convertStreamChunksToNonStream([][]byte{
		[]byte(`{"response":{"candidates":[{"index":3,"content":{"role":"model","parts":[{"text":"answer"}]},"safety_ratings":[{"category":"HARM_CATEGORY_HARASSMENT"}],"citation_metadata":{"citation_sources":[{"uri":"https://example.org"}]},"grounding_metadata":{"webSearchQueries":["example"]},"logprobs_result":{"chosenCandidates":[{"token":"answer"}]},"avg_logprobs":-0.5}],"prompt_feedback":{"blockReasonMessage":"feedback"}}}`),
		[]byte(`{"response":{"candidates":[{"finish_reason":"STOP"}]}}`),
		[]byte(`{"response":{"candidates":[],"usage_metadata":{"total_token_count":19}},"trace_id":"trailing-trace"}`),
		[]byte(`{"usage_metadata":{"total_token_count":20}}`),
	})
	for path, want := range map[string]string{
		"response.candidates.0.index":                                   "3",
		"response.candidates.0.finishReason":                            "STOP",
		"response.candidates.0.content.parts.0.text":                    "answer",
		"response.candidates.0.safetyRatings.0.category":                "HARM_CATEGORY_HARASSMENT",
		"response.candidates.0.citationMetadata.citationSources.0.uri":  "https://example.org",
		"response.candidates.0.groundingMetadata.webSearchQueries.0":    "example",
		"response.candidates.0.logprobsResult.chosenCandidates.0.token": "answer",
		"response.candidates.0.avgLogprobs":                             "-0.5",
		"response.promptFeedback.blockReasonMessage":                    "feedback",
		"response.usageMetadata.total_token_count":                      "20",
		"traceId": "trailing-trace",
	} {
		if got := ojson.GetBytes(result, path).String(); got != want {
			t.Errorf("%s = %q, want %q; response = %s", path, got, want, result)
		}
	}
}
