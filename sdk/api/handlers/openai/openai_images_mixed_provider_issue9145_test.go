package openai

import (
	"bytes"
	"context"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/MoeForge/moego/ojson"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	geminiresponses "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/gemini/openai/responses"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestImagesMixedGeminiAndOpenAICompatSharedModel_Issue9145(t *testing.T) {
	const (
		sharedModel   = "gemini-nano-banana-3"
		compatUpModel = "ai-studio/gemini-nano-banana-3"
		pngB64        = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a8g0AAAAASUVORK5CYII="
		compatName    = "compat-mock"
	)

	for _, order := range []string{"gemini_then_compat", "compat_then_gemini"} {
		t.Run(order, func(t *testing.T) {
			var (
				mu            sync.Mutex
				geminiHits    int
				compatHits    int
				unexpectedHit string
			)

			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, errRead := io.ReadAll(r.Body)
				if errRead != nil {
					t.Errorf("read upstream body: %v", errRead)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				path := r.URL.Path

				switch {
				case strings.Contains(path, ":generateContent") || strings.Contains(path, ":streamGenerateContent"):
					ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
					if !strings.HasPrefix(ct, "application/json") {
						t.Errorf("gemini route Content-Type = %q, want application/json", ct)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					contents := ojson.GetBytesNoCopy(raw, "contents")
					if !contents.Exists() || !contents.IsArray() || len(contents.Array()) == 0 {
						t.Errorf("gemini route missing contents: path=%s body=%s", path, string(raw))
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					modalities := ojson.GetBytesNoCopy(raw, "generationConfig.responseModalities")
					hasImageMod := false
					for _, item := range modalities.Array() {
						if strings.EqualFold(strings.TrimSpace(item.String()), "IMAGE") {
							hasImageMod = true
							break
						}
					}
					if !hasImageMod {
						t.Errorf("gemini route missing IMAGE responseModalities: path=%s body=%s", path, string(raw))
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					mu.Lock()
					geminiHits++
					mu.Unlock()

					respJSON := `{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"` + pngB64 + `"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":10,"totalTokenCount":15}}`
					if strings.Contains(path, ":streamGenerateContent") {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(w, "data: "+respJSON+"\n\n")
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, respJSON)
					return

				case strings.HasSuffix(path, "/images/generations"):
					if gotModel := ojson.GetBytesNoCopy(raw, "model").String(); gotModel != compatUpModel {
						t.Errorf("compat generations model = %q, want %q; body=%s", gotModel, compatUpModel, string(raw))
					}
					if gotPrompt := ojson.GetBytesNoCopy(raw, "prompt").String(); gotPrompt != "coffee" {
						t.Errorf("compat generations prompt = %q, want coffee; body=%s", gotPrompt, string(raw))
					}
					mu.Lock()
					compatHits++
					mu.Unlock()
					if ojson.GetBytesNoCopy(raw, "stream").Bool() {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(w, "event: image_generation.completed\ndata: {\"type\":\"image_generation.completed\",\"b64_json\":\""+pngB64+"\"}\n\n")
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"created":1700000000,"data":[{"b64_json":"`+pngB64+`"}]}`)
					return

				case strings.HasSuffix(path, "/images/edits"):
					ct := r.Header.Get("Content-Type")
					isStream := false
					mediaType, params, errParse := mime.ParseMediaType(ct)
					if errParse == nil && strings.HasPrefix(strings.ToLower(mediaType), "multipart/") {
						mr := multipart.NewReader(bytes.NewReader(raw), params["boundary"])
						form, errForm := mr.ReadForm(8 << 20)
						if errForm != nil {
							t.Errorf("compat multipart read: %v", errForm)
							w.WriteHeader(http.StatusBadRequest)
							return
						}
						defer func() {
							if errRemove := form.RemoveAll(); errRemove != nil {
								t.Errorf("remove multipart form: %v", errRemove)
							}
						}()
						if vals := form.Value["model"]; len(vals) != 1 || vals[0] != compatUpModel {
							t.Errorf("compat multipart model = %#v, want [%q]", vals, compatUpModel)
						}
						if vals := form.Value["prompt"]; len(vals) != 1 || vals[0] != "coffee" {
							t.Errorf("compat multipart prompt = %#v, want [coffee]", vals)
						}
						if len(form.File["image"]) == 0 {
							t.Errorf("compat multipart missing image file")
						}
						if vals := form.Value["stream"]; len(vals) > 0 && vals[0] == "true" {
							isStream = true
						}
					} else {
						if gotModel := ojson.GetBytesNoCopy(raw, "model").String(); gotModel != compatUpModel {
							t.Errorf("compat json edits model = %q, want %q; body=%s", gotModel, compatUpModel, string(raw))
						}
						if gotPrompt := ojson.GetBytesNoCopy(raw, "prompt").String(); gotPrompt != "coffee" {
							t.Errorf("compat json edits prompt = %q, want coffee; body=%s", gotPrompt, string(raw))
						}
						isStream = ojson.GetBytesNoCopy(raw, "stream").Bool()
					}
					mu.Lock()
					compatHits++
					mu.Unlock()
					if isStream {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(w, "event: image_edit.completed\ndata: {\"type\":\"image_edit.completed\",\"b64_json\":\""+pngB64+"\"}\n\n")
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"created":1700000000,"data":[{"b64_json":"`+pngB64+`"}]}`)
					return

				default:
					mu.Lock()
					unexpectedHit = path + " body=" + string(raw)
					mu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"wrong route"}}]}`)
				}
			}))
			defer upstream.Close()

			compatProvider := util.OpenAICompatibleProviderKey(compatName)
			cfg := &internalconfig.Config{
				SDKConfig: sdkconfig.SDKConfig{},
				OpenAICompatibility: []internalconfig.OpenAICompatibility{
					{
						Name:    compatName,
						BaseURL: upstream.URL,
						Models: []internalconfig.OpenAICompatibilityModel{
							{Name: compatUpModel, Alias: sharedModel, Image: true},
						},
					},
				},
			}

			manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
			manager.SetConfig(cfg)
			manager.RegisterExecutor(runtimeexecutor.NewGeminiExecutor(cfg))
			manager.RegisterExecutor(runtimeexecutor.NewOpenAICompatExecutor(compatProvider, cfg))

			geminiAuth := &coreauth.Auth{
				ID:       "issue9145-gemini-" + order,
				Provider: "gemini",
				Status:   coreauth.StatusActive,
				Attributes: map[string]string{
					"api_key":  "mock",
					"base_url": upstream.URL,
				},
			}
			compatAuth := &coreauth.Auth{
				ID:       "issue9145-compat-" + order,
				Provider: compatProvider,
				Status:   coreauth.StatusActive,
				Attributes: map[string]string{
					"api_key":      "mock",
					"base_url":     upstream.URL,
					"compat_name":  compatName,
					"provider_key": compatProvider,
				},
			}

			if _, errReg := manager.Register(context.Background(), geminiAuth); errReg != nil {
				t.Fatalf("register gemini auth: %v", errReg)
			}
			if _, errReg := manager.Register(context.Background(), compatAuth); errReg != nil {
				t.Fatalf("register compat auth: %v", errReg)
			}

			modelRegistry := registry.GetGlobalRegistry()
			regGemini := func() {
				modelRegistry.RegisterClient(geminiAuth.ID, geminiAuth.Provider, []*registry.ModelInfo{
					{
						ID:                        sharedModel,
						Object:                    "model",
						OwnedBy:                   "google",
						Type:                      "gemini",
						Name:                      "models/" + sharedModel,
						SupportedInputModalities:  []string{"text", "image", "video"},
						SupportedOutputModalities: []string{"text", "image"},
					},
				})
			}
			regCompat := func() {
				modelRegistry.RegisterClient(compatAuth.ID, compatAuth.Provider, []*registry.ModelInfo{
					{
						ID:              sharedModel,
						MetadataModelID: compatUpModel,
						Object:          "model",
						OwnedBy:         compatName,
						Type:            registry.OpenAIImageModelType,
					},
				})
			}
			if order == "gemini_then_compat" {
				regGemini()
				regCompat()
			} else {
				regCompat()
				regGemini()
			}
			manager.RefreshSchedulerEntry(geminiAuth.ID)
			manager.RefreshSchedulerEntry(compatAuth.ID)
			t.Cleanup(func() {
				modelRegistry.UnregisterClient(geminiAuth.ID)
				modelRegistry.UnregisterClient(compatAuth.ID)
			})

			base := handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)
			handler := NewOpenAIAPIHandler(base)

			resetCounts := func() {
				mu.Lock()
				geminiHits = 0
				compatHits = 0
				unexpectedHit = ""
				mu.Unlock()
			}

			t.Run("generations_non_stream", func(t *testing.T) {
				resetCounts()
				for i := 0; i < 2; i++ {
					body := strings.NewReader(`{"model":"gemini-nano-banana-3","prompt":"coffee"}`)
					resp := performImagesEndpointRequest(t, imagesGenerationsPath, "application/json", body, handler.ImagesGenerations)
					if resp.Code != http.StatusOK {
						t.Fatalf("attempt %d: status = %d, want 200; body=%s", i, resp.Code, resp.Body.String())
					}
					if got := ojson.GetBytesNoCopy(resp.Body.Bytes(), "data.0.b64_json").String(); got != pngB64 {
						t.Fatalf("attempt %d: data.0.b64_json = %q, want %q; body=%s", i, got, pngB64, resp.Body.String())
					}
				}
				mu.Lock()
				g, c, u := geminiHits, compatHits, unexpectedHit
				mu.Unlock()
				if u != "" {
					t.Fatalf("unexpected upstream route hit: %s", u)
				}
				if g == 0 || c == 0 {
					t.Fatalf("expected both providers hit via round-robin, got gemini=%d compat=%d", g, c)
				}
			})

			t.Run("edits_multipart_non_stream", func(t *testing.T) {
				resetCounts()
				for i := 0; i < 2; i++ {
					var buf bytes.Buffer
					writer := multipart.NewWriter(&buf)
					_ = writer.WriteField("model", sharedModel)
					_ = writer.WriteField("prompt", "coffee")
					imgPart, errPart := writer.CreateFormFile("image", "edit.png")
					if errPart != nil {
						t.Fatalf("create form file: %v", errPart)
					}
					_, _ = imgPart.Write([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a})
					if errClose := writer.Close(); errClose != nil {
						t.Fatalf("close writer: %v", errClose)
					}

					resp := performImagesEndpointRequest(t, imagesEditsPath, writer.FormDataContentType(), &buf, handler.ImagesEdits)
					if resp.Code != http.StatusOK {
						t.Fatalf("attempt %d: status = %d, want 200; body=%s", i, resp.Code, resp.Body.String())
					}
					if got := ojson.GetBytesNoCopy(resp.Body.Bytes(), "data.0.b64_json").String(); got != pngB64 {
						t.Fatalf("attempt %d: data.0.b64_json = %q, want %q; body=%s", i, got, pngB64, resp.Body.String())
					}
				}
				mu.Lock()
				g, c, u := geminiHits, compatHits, unexpectedHit
				mu.Unlock()
				if u != "" {
					t.Fatalf("unexpected upstream route hit: %s", u)
				}
				if g == 0 || c == 0 {
					t.Fatalf("expected both providers hit via round-robin, got gemini=%d compat=%d", g, c)
				}
			})

			t.Run("edits_json_non_stream", func(t *testing.T) {
				resetCounts()
				for i := 0; i < 2; i++ {
					body := strings.NewReader(`{"model":"gemini-nano-banana-3","prompt":"coffee","images":[{"image_url":"data:image/png;base64,` + pngB64 + `"}]}`)
					resp := performImagesEndpointRequest(t, imagesEditsPath, "application/json", body, handler.ImagesEdits)
					if resp.Code != http.StatusOK {
						t.Fatalf("attempt %d: status = %d, want 200; body=%s", i, resp.Code, resp.Body.String())
					}
					if got := ojson.GetBytesNoCopy(resp.Body.Bytes(), "data.0.b64_json").String(); got != pngB64 {
						t.Fatalf("attempt %d: data.0.b64_json = %q, want %q; body=%s", i, got, pngB64, resp.Body.String())
					}
				}
				mu.Lock()
				g, c, u := geminiHits, compatHits, unexpectedHit
				mu.Unlock()
				if u != "" {
					t.Fatalf("unexpected upstream route hit: %s", u)
				}
				if g == 0 || c == 0 {
					t.Fatalf("expected both providers hit via round-robin, got gemini=%d compat=%d", g, c)
				}
			})

			t.Run("generations_stream", func(t *testing.T) {
				resetCounts()
				for i := 0; i < 2; i++ {
					body := strings.NewReader(`{"model":"gemini-nano-banana-3","prompt":"coffee","stream":true}`)
					resp := performImagesEndpointRequest(t, imagesGenerationsPath, "application/json", body, handler.ImagesGenerations)
					if resp.Code != http.StatusOK {
						t.Fatalf("attempt %d: status = %d, want 200; body=%s", i, resp.Code, resp.Body.String())
					}
					if !strings.Contains(resp.Body.String(), "image_generation.completed") || !strings.Contains(resp.Body.String(), pngB64) {
						t.Fatalf("attempt %d: missing image_generation.completed event with image: %s", i, resp.Body.String())
					}
				}
				mu.Lock()
				g, c, u := geminiHits, compatHits, unexpectedHit
				mu.Unlock()
				if u != "" {
					t.Fatalf("unexpected upstream route hit: %s", u)
				}
				if g == 0 || c == 0 {
					t.Fatalf("expected both providers hit via round-robin, got gemini=%d compat=%d", g, c)
				}
			})

			t.Run("edits_multipart_stream", func(t *testing.T) {
				resetCounts()
				for i := 0; i < 2; i++ {
					var buf bytes.Buffer
					writer := multipart.NewWriter(&buf)
					_ = writer.WriteField("model", sharedModel)
					_ = writer.WriteField("prompt", "coffee")
					_ = writer.WriteField("stream", "true")
					imgPart, errPart := writer.CreateFormFile("image", "edit.png")
					if errPart != nil {
						t.Fatalf("create form file: %v", errPart)
					}
					_, _ = imgPart.Write([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a})
					if errClose := writer.Close(); errClose != nil {
						t.Fatalf("close writer: %v", errClose)
					}

					resp := performImagesEndpointRequest(t, imagesEditsPath, writer.FormDataContentType(), &buf, handler.ImagesEdits)
					if resp.Code != http.StatusOK {
						t.Fatalf("attempt %d: status = %d, want 200; body=%s", i, resp.Code, resp.Body.String())
					}
					if !strings.Contains(resp.Body.String(), "image_edit.completed") || !strings.Contains(resp.Body.String(), pngB64) {
						t.Fatalf("attempt %d: missing image_edit.completed event with image: %s", i, resp.Body.String())
					}
				}
				mu.Lock()
				g, c, u := geminiHits, compatHits, unexpectedHit
				mu.Unlock()
				if u != "" {
					t.Fatalf("unexpected upstream route hit: %s", u)
				}
				if g == 0 || c == 0 {
					t.Fatalf("expected both providers hit via round-robin, got gemini=%d compat=%d", g, c)
				}
			})

			t.Run("edits_json_stream", func(t *testing.T) {
				resetCounts()
				for i := 0; i < 2; i++ {
					body := strings.NewReader(`{"model":"gemini-nano-banana-3","prompt":"coffee","stream":true,"images":[{"image_url":"data:image/png;base64,` + pngB64 + `"}]}`)
					resp := performImagesEndpointRequest(t, imagesEditsPath, "application/json", body, handler.ImagesEdits)
					if resp.Code != http.StatusOK {
						t.Fatalf("attempt %d: status = %d, want 200; body=%s", i, resp.Code, resp.Body.String())
					}
					if !strings.Contains(resp.Body.String(), "image_edit.completed") || !strings.Contains(resp.Body.String(), pngB64) {
						t.Fatalf("attempt %d: missing image_edit.completed event with image: %s", i, resp.Body.String())
					}
				}
				mu.Lock()
				g, c, u := geminiHits, compatHits, unexpectedHit
				mu.Unlock()
				if u != "" {
					t.Fatalf("unexpected upstream route hit: %s", u)
				}
				if g == 0 || c == 0 {
					t.Fatalf("expected both providers hit via round-robin, got gemini=%d compat=%d", g, c)
				}
			})

			t.Run("translator_model_supports_image_generation_not_shadowed", func(t *testing.T) {
				if !geminiresponses.ModelSupportsImageGeneration(sharedModel) {
					t.Fatalf("ModelSupportsImageGeneration(%q) = false under order %s, want true", sharedModel, order)
				}
			})
		})
	}
}

func TestImagesMixedProviderFailoverAndPayloadBarrier_Issue9145(t *testing.T) {
	const (
		sharedModel   = "gemini-nano-banana-3"
		compatUpModel = "ai-studio/gemini-nano-banana-3"
		pngB64        = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a8g0AAAAASUVORK5CYII="
		compatName    = "compat-failover"
	)

	cases := []struct {
		name       string
		failGemini bool
		failCompat bool
	}{
		{name: "gemini_503_failover_to_compat", failGemini: true, failCompat: false},
		{name: "compat_503_failover_to_gemini", failGemini: false, failCompat: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu             sync.Mutex
				geminiHits     int
				compatHits     int
				lastGeminiBody []byte
				lastCompatBody []byte
			)

			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				switch {
				case strings.Contains(r.URL.Path, ":generateContent"):
					mu.Lock()
					geminiHits++
					lastGeminiBody = bytes.Clone(raw)
					mu.Unlock()
					if tc.failGemini {
						w.WriteHeader(http.StatusServiceUnavailable)
						_, _ = io.WriteString(w, `{"error":{"message":"gemini temporarily unavailable"}}`)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"`+pngB64+`"}}]},"finishReason":"STOP"}]}`)
				case strings.HasSuffix(r.URL.Path, "/images/generations"), strings.HasSuffix(r.URL.Path, "/images/edits"):
					mu.Lock()
					compatHits++
					lastCompatBody = bytes.Clone(raw)
					mu.Unlock()
					if tc.failCompat {
						w.WriteHeader(http.StatusServiceUnavailable)
						_, _ = io.WriteString(w, `{"error":{"message":"compat temporarily unavailable"}}`)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"created":1700000001,"data":[{"b64_json":"`+pngB64+`"}]}`)
				default:
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer upstream.Close()

			compatProvider := util.OpenAICompatibleProviderKey(compatName)
			cfg := &internalconfig.Config{
				SDKConfig: sdkconfig.SDKConfig{},
				OpenAICompatibility: []internalconfig.OpenAICompatibility{
					{
						Name:    compatName,
						BaseURL: upstream.URL,
						Models: []internalconfig.OpenAICompatibilityModel{
							{Name: compatUpModel, Alias: sharedModel, Image: true},
						},
					},
				},
			}
			cfg.Payload.Default = []internalconfig.PayloadRule{
				{
					Models: []internalconfig.PayloadModelRule{{Name: sharedModel, Protocol: "gemini"}},
					Params: map[string]any{"generationConfig.imageConfig.imageSize": "2K"},
				},
				{
					Models: []internalconfig.PayloadModelRule{{Name: sharedModel, Protocol: "openai"}},
					Params: map[string]any{"size": "1024x1024", "response_format": "url"},
				},
			}

			manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
			manager.SetConfig(cfg)
			manager.RegisterExecutor(runtimeexecutor.NewGeminiExecutor(cfg))
			manager.RegisterExecutor(runtimeexecutor.NewOpenAICompatExecutor(compatProvider, cfg))

			geminiAuth := &coreauth.Auth{
				ID:       "issue9145-failover-gemini-" + tc.name,
				Provider: "gemini",
				Status:   coreauth.StatusActive,
				Attributes: map[string]string{
					"api_key":  "mock",
					"base_url": upstream.URL,
				},
			}
			compatAuth := &coreauth.Auth{
				ID:       "issue9145-failover-compat-" + tc.name,
				Provider: compatProvider,
				Status:   coreauth.StatusActive,
				Attributes: map[string]string{
					"api_key":      "mock",
					"base_url":     upstream.URL,
					"compat_name":  compatName,
					"provider_key": compatProvider,
				},
			}
			if _, errReg := manager.Register(context.Background(), geminiAuth); errReg != nil {
				t.Fatalf("register gemini auth: %v", errReg)
			}
			if _, errReg := manager.Register(context.Background(), compatAuth); errReg != nil {
				t.Fatalf("register compat auth: %v", errReg)
			}

			modelRegistry := registry.GetGlobalRegistry()
			modelRegistry.RegisterClient(geminiAuth.ID, geminiAuth.Provider, []*registry.ModelInfo{
				{
					ID:                        sharedModel,
					Object:                    "model",
					OwnedBy:                   "google",
					Type:                      "gemini",
					Name:                      "models/" + sharedModel,
					SupportedInputModalities:  []string{"text", "image"},
					SupportedOutputModalities: []string{"text", "image"},
				},
			})
			modelRegistry.RegisterClient(compatAuth.ID, compatAuth.Provider, []*registry.ModelInfo{
				{
					ID:              sharedModel,
					MetadataModelID: compatUpModel,
					Object:          "model",
					OwnedBy:         compatName,
					Type:            registry.OpenAIImageModelType,
				},
			})
			manager.RefreshSchedulerEntry(geminiAuth.ID)
			manager.RefreshSchedulerEntry(compatAuth.ID)
			t.Cleanup(func() {
				modelRegistry.UnregisterClient(geminiAuth.ID)
				modelRegistry.UnregisterClient(compatAuth.ID)
			})

			handler := NewOpenAIAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))

			// Execute up to 2 requests so even if round-robin hits the healthy provider first,
			// we deterministically observe a single request that hits the failing provider and fails over.
			var failoverResp *httptest.ResponseRecorder
			failoverObserved := false
			for attempt := 0; attempt < 2; attempt++ {
				mu.Lock()
				beforeG, beforeC := geminiHits, compatHits
				mu.Unlock()

				resp := performImagesEndpointRequest(t, imagesGenerationsPath, "application/json", strings.NewReader(`{"model":"gemini-nano-banana-3","prompt":"coffee"}`), handler.ImagesGenerations)
				if resp.Code != http.StatusOK {
					t.Fatalf("%s attempt %d status = %d, want 200; body=%s", tc.name, attempt, resp.Code, resp.Body.String())
				}

				mu.Lock()
				deltaG, deltaC := geminiHits-beforeG, compatHits-beforeC
				mu.Unlock()
				if deltaG >= 1 && deltaC >= 1 {
					failoverObserved = true
					failoverResp = resp
					break
				}
			}
			if !failoverObserved || failoverResp == nil {
				mu.Lock()
				g, c := geminiHits, compatHits
				mu.Unlock()
				t.Fatalf("%s did not observe cross-provider failover within 2 requests (geminiHits=%d, compatHits=%d)", tc.name, g, c)
			}

			mu.Lock()
			gotCompatBody := bytes.Clone(lastCompatBody)
			gotGeminiBody := bytes.Clone(lastGeminiBody)
			mu.Unlock()

			// Also verify multipart /v1/images/edits observes real cross-provider failover on a fresh manager.
			editManager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
			editManager.SetConfig(cfg)
			editManager.RegisterExecutor(runtimeexecutor.NewGeminiExecutor(cfg))
			editManager.RegisterExecutor(runtimeexecutor.NewOpenAICompatExecutor(compatProvider, cfg))
			_, _ = editManager.Register(context.Background(), geminiAuth.Clone())
			_, _ = editManager.Register(context.Background(), compatAuth.Clone())
			editManager.RefreshSchedulerEntry(geminiAuth.ID)
			editManager.RefreshSchedulerEntry(compatAuth.ID)
			editHandler := NewOpenAIAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, editManager))
			editFailoverObserved := false
			for attempt := 0; attempt < 2; attempt++ {
				mu.Lock()
				beforeG, beforeC := geminiHits, compatHits
				mu.Unlock()
				var editBuf bytes.Buffer
				editWriter := multipart.NewWriter(&editBuf)
				_ = editWriter.WriteField("model", sharedModel)
				_ = editWriter.WriteField("prompt", "coffee")
				imgPart, errPart := editWriter.CreateFormFile("image", "edit.png")
				if errPart != nil {
					t.Fatalf("create form file: %v", errPart)
				}
				_, _ = imgPart.Write([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a})
				if errClose := editWriter.Close(); errClose != nil {
					t.Fatalf("close writer: %v", errClose)
				}
				editResp := performImagesEndpointRequest(t, imagesEditsPath, editWriter.FormDataContentType(), &editBuf, editHandler.ImagesEdits)
				if editResp.Code != http.StatusOK {
					t.Fatalf("%s multipart edits failover attempt %d status = %d, want 200; body=%s", tc.name, attempt, editResp.Code, editResp.Body.String())
				}
				mu.Lock()
				deltaG, deltaC := geminiHits-beforeG, compatHits-beforeC
				mu.Unlock()
				if deltaG >= 1 && deltaC >= 1 {
					editFailoverObserved = true
					break
				}
			}
			if !editFailoverObserved {
				mu.Lock()
				g, c := geminiHits, compatHits
				mu.Unlock()
				t.Fatalf("%s multipart edits did not observe cross-provider failover within 2 requests (geminiHits=%d, compatHits=%d)", tc.name, g, c)
			}

			if tc.failGemini {
				if gotSize := ojson.GetBytesNoCopy(gotCompatBody, "size").String(); gotSize != "1024x1024" {
					t.Fatalf("compat payload.default size = %q, want 1024x1024; body=%s", gotSize, string(gotCompatBody))
				}
				if gotURL := ojson.GetBytesNoCopy(failoverResp.Body.Bytes(), "data.0.url").String(); !strings.HasPrefix(gotURL, "data:image/png;base64,") {
					t.Fatalf("compat payload.default response_format=url not honored: body=%s", failoverResp.Body.String())
				}
			} else {
				if gotImgSize := ojson.GetBytesNoCopy(gotGeminiBody, "generationConfig.imageConfig.imageSize").String(); gotImgSize != "2K" {
					t.Fatalf("gemini payload.default imageSize = %q, want 2K; body=%s", gotImgSize, string(gotGeminiBody))
				}
				// Failed compat attempt mutated response_format=url via payload rule,
				// but Gemini succeeded without changing response_format, so client default b64_json must be preserved.
				if gotB64 := ojson.GetBytesNoCopy(failoverResp.Body.Bytes(), "data.0.b64_json").String(); gotB64 != pngB64 {
					t.Fatalf("failed compat response_format=url polluted Gemini failover response: body=%s", failoverResp.Body.String())
				}
				if ojson.GetBytesNoCopy(failoverResp.Body.Bytes(), "data.0.url").Exists() {
					t.Fatalf("unexpected url field in Gemini failover response: body=%s", failoverResp.Body.String())
				}
			}
		})
	}
}

func TestImagesExcludesNonImageProvidersSharingModel_Issue9145(t *testing.T) {
	const pngB64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a8g0AAAAASUVORK5CYII="

	t.Run("excludes_chat_only_compat_when_gemini_is_image_capable", func(t *testing.T) {
		const (
			sharedModel = "gemini-nano-banana-3"
			compatName  = "compat-chat-only"
		)
		var (
			mu         sync.Mutex
			geminiHits int
			compatHits int
		)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, ":generateContent") {
				mu.Lock()
				geminiHits++
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"`+pngB64+`"}}]},"finishReason":"STOP"}]}`)
				return
			}
			mu.Lock()
			compatHits++
			mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer upstream.Close()

		compatProvider := util.OpenAICompatibleProviderKey(compatName)
		cfg := &internalconfig.Config{
			SDKConfig: sdkconfig.SDKConfig{},
			OpenAICompatibility: []internalconfig.OpenAICompatibility{
				{
					Name:    compatName,
					BaseURL: upstream.URL,
					Models:  []internalconfig.OpenAICompatibilityModel{{Name: sharedModel, Image: false}},
				},
			},
		}
		manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
		manager.SetConfig(cfg)
		manager.RegisterExecutor(runtimeexecutor.NewGeminiExecutor(cfg))
		manager.RegisterExecutor(runtimeexecutor.NewOpenAICompatExecutor(compatProvider, cfg))

		geminiAuth := &coreauth.Auth{
			ID: "issue9145-excl-gemini", Provider: "gemini", Status: coreauth.StatusActive,
			Attributes: map[string]string{"api_key": "mock", "base_url": upstream.URL},
		}
		compatAuth := &coreauth.Auth{
			ID: "issue9145-excl-compat-chat", Provider: compatProvider, Status: coreauth.StatusActive,
			Attributes: map[string]string{"api_key": "mock", "base_url": upstream.URL, "compat_name": compatName, "provider_key": compatProvider},
		}
		_, _ = manager.Register(context.Background(), geminiAuth)
		_, _ = manager.Register(context.Background(), compatAuth)

		modelRegistry := registry.GetGlobalRegistry()
		modelRegistry.RegisterClient(geminiAuth.ID, geminiAuth.Provider, []*registry.ModelInfo{
			{ID: sharedModel, Object: "model", OwnedBy: "google", Type: "gemini", SupportedOutputModalities: []string{"text", "image"}},
		})
		modelRegistry.RegisterClient(compatAuth.ID, compatAuth.Provider, []*registry.ModelInfo{
			{ID: sharedModel, Object: "model", OwnedBy: compatName, Type: "openai-compatibility"},
		})
		manager.RefreshSchedulerEntry(geminiAuth.ID)
		manager.RefreshSchedulerEntry(compatAuth.ID)
		t.Cleanup(func() {
			modelRegistry.UnregisterClient(geminiAuth.ID)
			modelRegistry.UnregisterClient(compatAuth.ID)
		})

		handler := NewOpenAIAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
		for i := 0; i < 3; i++ {
			resp := performImagesEndpointRequest(t, imagesGenerationsPath, "application/json", strings.NewReader(`{"model":"gemini-nano-banana-3","prompt":"coffee"}`), handler.ImagesGenerations)
			if resp.Code != http.StatusOK {
				t.Fatalf("attempt %d: status = %d, want 200; body=%s", i, resp.Code, resp.Body.String())
			}
		}
		mu.Lock()
		g, c := geminiHits, compatHits
		mu.Unlock()
		if g != 3 || c != 0 {
			t.Fatalf("hits = (gemini=%d, compat=%d), want (3, 0)", g, c)
		}
	})

	t.Run("excludes_text_only_gemini_when_compat_is_image_capable", func(t *testing.T) {
		const (
			sharedModel = "gemini-2.5-pro"
			compatName  = "compat-image-only"
		)
		var (
			mu         sync.Mutex
			geminiHits int
			compatHits int
		)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/images/generations") {
				mu.Lock()
				compatHits++
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"created":1700000001,"data":[{"b64_json":"`+pngB64+`"}]}`)
				return
			}
			mu.Lock()
			geminiHits++
			mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer upstream.Close()

		compatProvider := util.OpenAICompatibleProviderKey(compatName)
		cfg := &internalconfig.Config{
			SDKConfig: sdkconfig.SDKConfig{},
			OpenAICompatibility: []internalconfig.OpenAICompatibility{
				{
					Name:    compatName,
					BaseURL: upstream.URL,
					Models:  []internalconfig.OpenAICompatibilityModel{{Name: sharedModel, Image: true}},
				},
			},
		}
		manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
		manager.SetConfig(cfg)
		manager.RegisterExecutor(runtimeexecutor.NewGeminiExecutor(cfg))
		manager.RegisterExecutor(runtimeexecutor.NewOpenAICompatExecutor(compatProvider, cfg))

		geminiAuth := &coreauth.Auth{
			ID: "issue9145-excl-gemini-text", Provider: "gemini", Status: coreauth.StatusActive,
			Attributes: map[string]string{"api_key": "mock", "base_url": upstream.URL},
		}
		compatAuth := &coreauth.Auth{
			ID: "issue9145-excl-compat-img", Provider: compatProvider, Status: coreauth.StatusActive,
			Attributes: map[string]string{"api_key": "mock", "base_url": upstream.URL, "compat_name": compatName, "provider_key": compatProvider},
		}
		_, _ = manager.Register(context.Background(), geminiAuth)
		_, _ = manager.Register(context.Background(), compatAuth)

		modelRegistry := registry.GetGlobalRegistry()
		modelRegistry.RegisterClient(geminiAuth.ID, geminiAuth.Provider, []*registry.ModelInfo{
			{ID: sharedModel, Object: "model", OwnedBy: "google", Type: "gemini", SupportedOutputModalities: []string{"text"}},
		})
		modelRegistry.RegisterClient(compatAuth.ID, compatAuth.Provider, []*registry.ModelInfo{
			{ID: sharedModel, Object: "model", OwnedBy: compatName, Type: registry.OpenAIImageModelType},
		})
		manager.RefreshSchedulerEntry(geminiAuth.ID)
		manager.RefreshSchedulerEntry(compatAuth.ID)
		t.Cleanup(func() {
			modelRegistry.UnregisterClient(geminiAuth.ID)
			modelRegistry.UnregisterClient(compatAuth.ID)
		})

		handler := NewOpenAIAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
		for i := 0; i < 3; i++ {
			resp := performImagesEndpointRequest(t, imagesGenerationsPath, "application/json", strings.NewReader(`{"model":"gemini-2.5-pro","prompt":"coffee"}`), handler.ImagesGenerations)
			if resp.Code != http.StatusOK {
				t.Fatalf("attempt %d: status = %d, want 200; body=%s", i, resp.Code, resp.Body.String())
			}
		}
		mu.Lock()
		g, c := geminiHits, compatHits
		mu.Unlock()
		if g != 0 || c != 3 {
			t.Fatalf("hits = (gemini=%d, compat=%d), want (0, 3)", g, c)
		}
	})

	t.Run("excludes_non_image_xai_sharing_gemini_image_model", func(t *testing.T) {
		const sharedModel = "gemini-nano-banana-3"
		var (
			mu         sync.Mutex
			geminiHits int
			xaiHits    int
		)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, ":generateContent") {
				mu.Lock()
				geminiHits++
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"`+pngB64+`"}}]},"finishReason":"STOP"}]}`)
				return
			}
			mu.Lock()
			xaiHits++
			mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer upstream.Close()

		cfg := &internalconfig.Config{SDKConfig: sdkconfig.SDKConfig{}}
		manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
		manager.SetConfig(cfg)
		manager.RegisterExecutor(runtimeexecutor.NewGeminiExecutor(cfg))
		manager.RegisterExecutor(runtimeexecutor.NewXAIExecutor(cfg))

		geminiAuth := &coreauth.Auth{
			ID: "issue9145-excl-xai-gemini", Provider: "gemini", Status: coreauth.StatusActive,
			Attributes: map[string]string{"api_key": "mock", "base_url": upstream.URL},
		}
		xaiAuth := &coreauth.Auth{
			ID: "issue9145-excl-xai-text", Provider: "xai", Status: coreauth.StatusActive,
			Attributes: map[string]string{"api_key": "mock", "base_url": upstream.URL},
		}
		_, _ = manager.Register(context.Background(), geminiAuth)
		_, _ = manager.Register(context.Background(), xaiAuth)

		modelRegistry := registry.GetGlobalRegistry()
		modelRegistry.RegisterClient(geminiAuth.ID, geminiAuth.Provider, []*registry.ModelInfo{
			{ID: sharedModel, Object: "model", OwnedBy: "google", Type: "gemini", SupportedOutputModalities: []string{"text", "image"}},
		})
		modelRegistry.RegisterClient(xaiAuth.ID, xaiAuth.Provider, []*registry.ModelInfo{
			{ID: sharedModel, Object: "model", OwnedBy: "xai", Type: "xai"},
		})
		manager.RefreshSchedulerEntry(geminiAuth.ID)
		manager.RefreshSchedulerEntry(xaiAuth.ID)
		t.Cleanup(func() {
			modelRegistry.UnregisterClient(geminiAuth.ID)
			modelRegistry.UnregisterClient(xaiAuth.ID)
		})

		handler := NewOpenAIAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
		for i := 0; i < 3; i++ {
			resp := performImagesEndpointRequest(t, imagesGenerationsPath, "application/json", strings.NewReader(`{"model":"gemini-nano-banana-3","prompt":"coffee"}`), handler.ImagesGenerations)
			if resp.Code != http.StatusOK {
				t.Fatalf("attempt %d: status = %d, want 200; body=%s", i, resp.Code, resp.Body.String())
			}
		}
		mu.Lock()
		g, x := geminiHits, xaiHits
		mu.Unlock()
		if g != 3 || x != 0 {
			t.Fatalf("hits = (gemini=%d, xai=%d), want (3, 0)", g, x)
		}
	})
}

func TestImagesGeminiTruncatedStreamDoesNotReplayAcrossProviders_Issue9145(t *testing.T) {
	const (
		sharedModel   = "gemini-nano-banana-3"
		compatUpModel = "ai-studio/gemini-nano-banana-3"
		compatName    = "compat-no-replay"
	)
	var (
		mu         sync.Mutex
		geminiHits int
		compatHits int
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, ":streamGenerateContent") {
			mu.Lock()
			geminiHits++
			mu.Unlock()
			// Emit an accepted SSE stream without a completion image, then close.
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"working..."}]}}]}`+"\n\n")
			return
		}
		mu.Lock()
		compatHits++
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `event: image_generation.completed`+"\n"+`data: {"type":"image_generation.completed","b64_json":"AA=="}`+"\n\n")
	}))
	defer upstream.Close()

	compatProvider := util.OpenAICompatibleProviderKey(compatName)
	cfg := &internalconfig.Config{
		SDKConfig: sdkconfig.SDKConfig{},
		OpenAICompatibility: []internalconfig.OpenAICompatibility{
			{
				Name:    compatName,
				BaseURL: upstream.URL,
				Models:  []internalconfig.OpenAICompatibilityModel{{Name: compatUpModel, Alias: sharedModel, Image: true}},
			},
		},
	}
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	manager.SetConfig(cfg)
	manager.RegisterExecutor(runtimeexecutor.NewGeminiExecutor(cfg))
	manager.RegisterExecutor(runtimeexecutor.NewOpenAICompatExecutor(compatProvider, cfg))

	geminiAuth := &coreauth.Auth{
		ID: "issue9145-trunc-gemini", Provider: "gemini", Status: coreauth.StatusActive,
		Attributes: map[string]string{"api_key": "mock", "base_url": upstream.URL},
	}
	compatAuth := &coreauth.Auth{
		ID: "issue9145-trunc-compat", Provider: compatProvider, Status: coreauth.StatusActive,
		Attributes: map[string]string{"api_key": "mock", "base_url": upstream.URL, "compat_name": compatName, "provider_key": compatProvider},
	}
	_, _ = manager.Register(context.Background(), geminiAuth)
	_, _ = manager.Register(context.Background(), compatAuth)

	modelRegistry := registry.GetGlobalRegistry()
	modelRegistry.RegisterClient(geminiAuth.ID, geminiAuth.Provider, []*registry.ModelInfo{
		{ID: sharedModel, Object: "model", OwnedBy: "google", Type: "gemini", SupportedOutputModalities: []string{"text", "image"}},
	})
	modelRegistry.RegisterClient(compatAuth.ID, compatAuth.Provider, []*registry.ModelInfo{
		{ID: sharedModel, MetadataModelID: compatUpModel, Object: "model", OwnedBy: compatName, Type: registry.OpenAIImageModelType},
	})
	manager.RefreshSchedulerEntry(geminiAuth.ID)
	manager.RefreshSchedulerEntry(compatAuth.ID)
	t.Cleanup(func() {
		modelRegistry.UnregisterClient(geminiAuth.ID)
		modelRegistry.UnregisterClient(compatAuth.ID)
	})

	handler := NewOpenAIAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
	sawTruncatedGemini := false
	for attempt := 0; attempt < 2; attempt++ {
		mu.Lock()
		beforeG, beforeC := geminiHits, compatHits
		mu.Unlock()
		resp := performImagesEndpointRequest(t, imagesGenerationsPath, "application/json", strings.NewReader(`{"model":"gemini-nano-banana-3","prompt":"coffee","stream":true}`), handler.ImagesGenerations)
		mu.Lock()
		deltaG, deltaC := geminiHits-beforeG, compatHits-beforeC
		mu.Unlock()
		if deltaG == 1 {
			sawTruncatedGemini = true
			if deltaC != 0 {
				t.Fatalf("truncated Gemini image stream replayed to compat provider (deltaG=%d, deltaC=%d, status=%d, body=%s)", deltaG, deltaC, resp.Code, resp.Body.String())
			}
			if resp.Code == http.StatusOK {
				t.Fatalf("expected non-200 error for truncated Gemini image stream, got 200: %s", resp.Body.String())
			}
			break
		}
	}
	if !sawTruncatedGemini {
		t.Fatal("expected Gemini to be selected at least once within 2 round-robin attempts")
	}
}
