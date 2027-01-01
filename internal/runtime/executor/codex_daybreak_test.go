package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func daybreakTestAuth(t *testing.T, url string) *coreauth.Auth {
	t.Helper()
	catalog, err := coreauth.ParseCodexCatalog([]byte(`{"models":[
		{"slug":"gpt-6-sol","available_access_programs":{"cyber":["standard","daybreak_blue"]}},
		{"slug":"gpt-5.4","available_access_programs":{"cyber":["daybreak_blue"]}},
		{"slug":"gpt-image-2","available_access_programs":{"cyber":["daybreak_blue"]}},
		{"slug":"gpt-6.3-astra","available_access_programs":{"cyber":["standard"]}},
		{"slug":"gpt-6-cyber","available_access_programs":{"cyber":["daybreak_red"]}}
	]}`), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	a := codexOAuthTestAuth(url)
	a.ID, a.CodexCatalog, a.Metadata["daybreak_blue"] = t.Name(), catalog, true
	return a
}

func registerDaybreakAuth(t *testing.T, m *coreauth.Manager, a *coreauth.Auth, model string) {
	t.Helper()
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { reg.UnregisterClient(a.ID) })
	if _, err := m.Register(t.Context(), a); err != nil {
		t.Fatal(err)
	}
}

// Preserve the ChatGPT origin for compression eligibility while sending to the fixture.
func daybreakLocalTransport(ctx context.Context, server *httptest.Server) context.Context {
	return context.WithValue(ctx, "cliproxy.roundtripper", roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		mapped := r.Clone(r.Context())
		mapped.URL.Scheme, mapped.URL.Host = "http", server.Listener.Addr().String()
		mapped.Host = mapped.URL.Host
		return http.DefaultTransport.RoundTrip(mapped)
	}))
}

func daybreakExecute(t *testing.T, ctx context.Context, m *coreauth.Manager, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (string, error) {
	if opts.Stream {
		result, err := m.ExecuteStream(ctx, []string{"codex"}, req, opts)
		if err != nil || result == nil {
			return "", err
		}
		if result.Headers.Get("Refresh") != "" {
			t.Error("stream forwarded a sign-in redirect")
		}
		return drainChunks(result)
	}
	resp, err := m.Execute(ctx, []string{"codex"}, req, opts)
	if resp.Headers.Get("Refresh") != "" {
		t.Error("response forwarded a sign-in redirect")
	}
	return string(resp.Payload), err
}

func TestCodexDaybreakDuplexGrant(t *testing.T) {
	for _, change := range []string{"siwc_refresh", "siwc_refresh_blue", "outer_refresh", "switch_off", "directory_revoked", "specialist_revoked", "login_during_dial", "specialist_during_dial", "blue_during_dial", "off_during_dial", "hardware_key", "followup_hardware_key"} {
		t.Run(change, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Codex.ResponseSteering, cfg.CodexResponseSteering = true, true
			exec := NewCodexWebsocketsExecutor(cfg)
			exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
			m := coreauth.NewManager(nil, nil, nil)
			m.SetConfig(cfg)
			m.RegisterExecutor(exec)
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			id, model := t.Name(), "gpt-6-sol"
			nestedRefresh := strings.HasPrefix(change, "siwc_refresh") || change == "followup_hardware_key"
			if change == "specialist_revoked" || change == "specialist_during_dial" {
				model = "gpt-6-cyber"
			}
			editGrant := func(a *coreauth.Auth) error {
				switch change {
				case "login_during_dial":
					a.Metadata["access_token"] = "new-grant"
				case "switch_off", "off_during_dial":
					a.Metadata["daybreak_blue"] = false
				case "blue_during_dial", "specialist_during_dial", "directory_revoked", "specialist_revoked":
					a.CodexCatalog = &coreauth.CodexCatalog{}
				}
				return nil
			}
			auth := daybreakTestAuth(t, "")
			outer, _ := auth.Metadata["access_token"].(string)
			var attempts, frames atomic.Int32
			done := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if nestedRefresh && r.Header.Get("Authorization") != "Bearer "+outer {
					t.Error("native Codex handshake used the nested credential")
				}
				if attempts.Add(1) != 1 {
					w.WriteHeader(400)
					return
				}
				defer close(done)
				if strings.HasSuffix(change, "_during_dial") {
					_, _, err := m.Modify(ctx, id, 0, editGrant)
					if err != nil {
						t.Error(err)
						return
					}
				}
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer func() { _ = conn.Close() }()
				_ = conn.SetReadDeadline(time.Now().Add(7 * time.Second))
				for i := 0; i < 2; i++ {
					_, data, errRead := conn.ReadMessage()
					if errRead != nil {
						return
					}
					frames.Add(1)
					blue := ojson.GetBytes(data, "access_programs.cyber").String() == "daybreak_blue"
					wantBlue := (i == 0 && change != "specialist_revoked" && change != "siwc_refresh") || change == "followup_hardware_key" || change == "siwc_refresh_blue"
					if blue != wantBlue {
						t.Errorf("unexpected Blue on turn %d: %v", i+1, blue)
					}
					if err = conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.created","response":{"id":"r%d","output":[]}}`, i))); err != nil {
						return
					}
					if change == "hardware_key" || (change == "followup_hardware_key" && i == 1) {
						_ = conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.failed","private":"sensitive-fixture","response":{"id":"r%d","error":{"code":"cyberPolicy","message":"Daybreak Blue must re-authenticate with a hardware key. sensitive-fixture","account_id":"sensitive-fixture"}}}`, i)))
						_, _, _ = conn.ReadMessage()
						return
					}
					if err = conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.completed","response":{"id":"r%d","output":[]}}`, i))); err != nil {
						return
					}
				}
				_, _, _ = conn.ReadMessage()
			}))
			defer server.Close()
			auth.Attributes["base_url"] = server.URL
			auth.Attributes["websockets"] = "true"
			if nestedRefresh || change == "outer_refresh" {
				auth.Metadata["use_siwc"] = true
				auth.Metadata["siwc"] = codexSIWCAuthForUpdateTest(server.URL).Metadata["siwc"]
				auth.Metadata["daybreak_blue"] = change != "siwc_refresh"
				ctx = coreauth.WithCodexClientRequest(ctx, true)
			}
			registerDaybreakAuth(t, m, auth, model)
			input := make(chan cliproxyexecutor.WebsocketInput, 1)
			ctx = cliproxyexecutor.WithWebsocketInput(cliproxyexecutor.WithDownstreamWebsocket(ctx), input)
			req := cliproxyexecutor.Request{Model: model, Payload: []byte(fmt.Sprintf(`{"model":%q,"input":[]}`, model))}
			opts := cliproxyexecutor.Options{SourceFormat: translator.FromString("codex"), Metadata: map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: id}}
			var observedChallenge atomic.Bool
			opts.WebSocketResponseObserver = func(_ context.Context, event cliproxyexecutor.WebSocketResponseEvent) {
				if strings.Contains(string(event.Payload), "sensitive-fixture") {
					t.Error("observer received private challenge metadata")
				}
				if event.EventType == "response.failed" && strings.Contains(string(event.Payload), "hardware key") {
					observedChallenge.Store(true)
				}
			}
			res, err := m.ExecuteStream(ctx, []string{"codex"}, req, opts)
			completed, failures := 0, 0
			if res != nil {
				for chunk := range res.Chunks {
					if chunk.Err != nil {
						err = chunk.Err
						continue
					}
					if strings.Contains(string(chunk.Payload), "sensitive-fixture") {
						t.Error("private hardware-key details reached the downstream socket")
					}
					switch ojson.GetBytes(chunk.Payload, "type").String() {
					case "response.failed":
						failures++
					case "response.completed":
						completed++
						if completed == 2 {
							cancel()
							continue
						}
						var errEdit error
						if nestedRefresh || change == "outer_refresh" {
							base, _ := m.GetByID(id)
							next := base.Clone()
							if nestedRefresh {
								next.Metadata["siwc"].(map[string]any)["access_token"] = "renewed"
							} else {
								next.Metadata["access_token"] = "renewed"
							}
							next.CodexRefreshPatch = codex.NewCredentialRefreshPatch(base.Metadata, next.Metadata, !nestedRefresh, nestedRefresh)
							_, errEdit = m.UpdateRefreshedAuth(ctx, base, next)
						} else {
							_, _, errEdit = m.Modify(ctx, id, 0, editGrant)
						}
						if errEdit != nil {
							t.Fatal(errEdit)
						}
						input <- cliproxyexecutor.WebsocketInput{Payload: []byte(`{"type":"response.create","input":[]}`)}
					}
				}
			}
			exec.CloseExecutionSession(id)
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("upstream socket remained open")
			}
			if attempts.Load() != 1 || ctx.Err() == context.DeadlineExceeded {
				t.Fatalf("attempts=%d, err=%v", attempts.Load(), err)
			}
			a, _ := m.GetByID(id)
			if nestedRefresh && a.ActiveCodexCatalog(time.Now()) != auth.CodexCatalog {
				t.Error("nested refresh discarded the native Codex catalog")
			}
			switch change {
			case "hardware_key", "followup_hardware_key":
				if !observedChallenge.Load() {
					t.Error("missing safe challenge event")
				}
				wantCompleted := 0
				if change == "followup_hardware_key" {
					wantCompleted = 1
				}
				if completed != wantCompleted || failures != 1 || err == nil || strings.Contains(err.Error(), "sensitive-fixture") || !a.DaybreakKeyRequired || a.Unavailable || int(frames.Load()) != wantCompleted+1 {
					t.Fatalf("failures=%d, recovery=%t, err=%v", failures, a.DaybreakKeyRequired, err)
				}
			case "login_during_dial", "specialist_during_dial", "blue_during_dial", "off_during_dial":
				if err == nil || frames.Load() != 0 {
					t.Fatalf("submitted on replaced grant: %v", err)
				}
			case "specialist_revoked", "outer_refresh":
				if err == nil || frames.Load() != 1 {
					t.Fatalf("submitted after a grant or entitlement change: %v", err)
				}
			default:
				if completed != 2 || frames.Load() != 2 {
					t.Fatalf("completed %d turns: %v", completed, err)
				}
			}
		})
	}
}

func TestCodexDaybreakWebsocketChallengePrivacy(t *testing.T) {
	payload := []byte(`{"type":"error","status":401,"headers":{"X-Private":"sensitive-fixture"},"body":{"error":{"code":"cyber_policy","message":"Daybreak Blue must re-authenticate with a hardware key. sensitive-fixture","account_id":"sensitive-fixture"}}}`)
	err, ok := parseCodexWebsocketError(payload)
	if !ok || !coreauth.IsDaybreakHardwareKeyError(err) || strings.Contains(err.Error(), "sensitive-fixture") ||
		ojson.Get(err.Error(), "error.code").String() != "cyber_policy" {
		t.Fatal("expected safe policy code and guidance for the WebSocket challenge")
	}
	if response, hasHeaders := err.(interface{ Headers() http.Header }); hasHeaders && len(response.Headers()) > 0 {
		t.Fatal("forwarded private provider headers")
	}
}

func TestCodexDaybreakHardwareChallengeStopsRealExecutor(t *testing.T) {
	const outgoingAccount = "private-outgoing-fixture"
	const rejection = `{"error":{"type":"authentication_error","code":"cyberPolicy","message":"You are approved for Daybreak Blue, but this session was not authenticated with an authorized hardware key. sensitive-fixture","account_id":"sensitive-fixture"},"access_token":"sensitive-fixture"}`
	for _, tc := range []struct {
		mode   string
		status int
	}{
		{"http", 400}, {"http", 401}, {"sse", 200}, {"zstd", 400}, {"zstd", 415}, {"redial", 400}, {"redial", 401},
		{"ws_gzip", 401}, {"ws_gzip", 426}, {"redial_gzip", 401}, {"redial_gzip", 426},
		{"nested", 400}, {"outer", 400}, {"outer_siwc_refresh", 400}, {"outer_replaced", 400},
		{"full", 401}, {"ws_full", 401}, {"override_account", 401}, {"override_token", 400},
		{"override_handshake", 401}, {"override_frame", 401},
		{"short", 401}, {"short_sse", 200}, {"short_hosted", 401}, {"short_hosted_sse", 200},
		{"short_direct", 401}, {"short_compact", 401}, {"ws_frame_full", 401}, {"ws_frame", 401},
		{"zstd_sse", 400}, {"zstd_sse", 415}, {"zstd_truncated_sse", 415},
		{"truncated", 401}, {"truncated_full", 400}, {"truncated_sse", 200}, {"truncated_sse", 401},
		{"truncated_ws", 401}, {"truncated_ws_sse", 400},
		{"ws_long", 426}, {"ws_long_full", 401}, {"redial_long", 426}, {"ws_long_message_first", 426},
		{"multiline", 200}, {"multiline_hosted", 200}, {"multiline_direct", 200}, {"split_sse_direct", 200},
		{"truncated", 200}, {"truncated_compact", 401}, {"truncated_hosted_sse", 200}, {"truncated_direct", 401},
	} {
		status := tc.status
		for _, stream := range []bool{false, true} {
			if stream && strings.HasSuffix(tc.mode, "_compact") {
				continue
			}
			t.Run(fmt.Sprintf("%s/status=%d/stream=%v", tc.mode, status, stream), func(t *testing.T) {
				var calls, writes atomic.Int32
				capture := logging.NewDeferredAPICapture()
				defer capture.Close()
				ctx := logging.WithDeferredAPICapture(t.Context(), capture)
				fullLog := strings.HasSuffix(tc.mode, "full")
				overridden := strings.HasPrefix(tc.mode, "override_")
				wsFrame := strings.HasPrefix(tc.mode, "ws_frame") || tc.mode == "override_frame"
				compressed := strings.HasPrefix(tc.mode, "zstd")
				gzipRejection := compressed || strings.HasSuffix(tc.mode, "_gzip")
				redial := strings.HasPrefix(tc.mode, "redial")
				truncated := strings.Contains(tc.mode, "truncated")
				outer := strings.HasPrefix(tc.mode, "outer")
				checkAccount := !overridden && tc.mode != "nested" && !outer
				ginCtx, _ := gin.CreateTestContext(httptest.NewRecorder())
				if fullLog {
					ginCtx.Request = httptest.NewRequest("POST", "/v1/responses", nil)
					ctx = context.WithValue(ctx, "gin", ginCtx)
				}
				rejectionBody := []byte(rejection)
				incomplete := strings.Contains(tc.mode, "_long")
				if incomplete {
					// A failed Gorilla upgrade retains only the first 1024 bytes.
					rejectionBody = []byte(strings.Replace(rejection, "sensitive-fixture", strings.Repeat("sensitive-fixture", 100), 1))
					if tc.mode == "ws_long_message_first" {
						raw := strings.Replace(string(rejectionBody), `"code":"cyberPolicy",`, "", 1)
						rejectionBody = []byte(strings.Replace(raw, `"account_id":`, `"code":"cyberPolicy","account_id":`, 1))
					}
				}
				if strings.HasPrefix(tc.mode, "multiline") {
					rejectionBody = []byte(strings.ReplaceAll(rejection, `,"`, ",\n  \""))
				}
				if strings.Contains(tc.mode, "sse") {
					rejectionBody = []byte("event: response.failed\ndata: {\"type\":\"response.failed\",\ndata: \"response\":" + rejection + "}\n\n")
				}
				if truncated {
					// Deliver the policy code and message, then break inside
					// private metadata before the document closes.
					rejectionBody = rejectionBody[:strings.Index(string(rejectionBody), `"account_id":`)+len(`"account_id":"sensitive-fixture`)]
				}
				if gzipRejection {
					rejectionBody = codexCompressedResponse(t, "gzip", rejectionBody)
				}
				m := coreauth.NewManager(nil, nil, nil)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					attempt := calls.Add(1)
					if checkAccount && r.Header.Get("ChatGPT-Account-ID") != outgoingAccount {
						t.Error("upstream did not receive the original account header")
					}
					if overridden {
						if tc.mode == "override_token" {
							if r.Header.Get("Authorization") != "Bearer different" {
								t.Error("missing bearer override")
							}
						} else if !slices.Contains(r.Header.Values("ChatGPT-Account-ID"), "different") {
							t.Error("missing account override")
						}
					}
					if wsFrame || (redial && attempt == 1) {
						conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
						if err != nil {
							t.Error(err)
							return
						}
						defer func() { _ = conn.Close() }()
						_, _, _ = conn.ReadMessage()
						if wsFrame {
							_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","status":401,"body":`+rejection+`}`))
						}
						return
					}
					if tc.mode == "nested" && r.Header.Get("Authorization") != "Bearer siwc-tok" ||
						outer && r.Header.Get("Authorization") != "Bearer outer-tok" {
						t.Error("request used the wrong grant")
					}
					if gzipRejection {
						if compressed && r.Header.Get("Content-Encoding") != "zstd" {
							t.Error("expected a compressed submission")
						}
						w.Header().Set("Content-Encoding", "gzip")
					}
					if tc.mode == "outer_siwc_refresh" || tc.mode == "outer_replaced" {
						base, _ := m.GetByID(t.Name() + "-a")
						next := base.Clone()
						nested := tc.mode == "outer_siwc_refresh"
						if nested {
							next.Metadata["siwc"].(map[string]any)["access_token"] = "renewed"
						} else {
							next.Metadata["refresh_token"] = "replacement"
						}
						next.CodexRefreshPatch = codex.NewCredentialRefreshPatch(base.Metadata, next.Metadata, !nested, nested)
						if updated, err := m.UpdateRefreshedAuth(ctx, base, next); err != nil || updated == nil || updated.CredentialVersion == base.CredentialVersion {
							t.Errorf("renewal failed to advance credential version: %v", err)
						}
					}
					w.Header().Set("Location", "https://example.invalid/sensitive-fixture")
					w.Header().Set("WWW-Authenticate", "Bearer sensitive-fixture")
					w.Header().Set("ChatGPT-Account-ID", "sensitive-fixture")
					w.Header().Set("X-Sign-In-URL", "https://example.invalid/sensitive-fixture")
					w.Header().Set("Link", `<https://example.invalid/sensitive-fixture>; rel="authenticate"`)
					w.Header().Set("Refresh", "0; url=https://example.invalid/sensitive-fixture")
					w.Header().Set("X-Request-ID", "safe-request-reference")
					if strings.HasPrefix(tc.mode, "short") || (truncated && !compressed && !fullLog) {
						w.Header().Set("Content-Length", fmt.Sprint(len(rejectionBody)+1))
					}
					w.WriteHeader(status)
					if strings.HasPrefix(tc.mode, "multiline") || strings.HasPrefix(tc.mode, "split_") {
						split := len(rejectionBody) / 2
						_, _ = w.Write(rejectionBody[:split])
						w.(http.Flusher).Flush()
						_, _ = w.Write(rejectionBody[split:])
						return
					}
					_, _ = w.Write(rejectionBody)
				}))
				defer server.Close()
				cfg := &config.Config{OAuthRequestScopedErrors: map[string][]config.RequestScopedErrorRule{
					"codex": {{Status: status, Match: []string{"hardware key"}, Action: coreauth.RequestScopedActionContinueAndCooldown},
						{Status: status, Match: []string{"incomplete"}, Action: coreauth.RequestScopedActionContinueAndCooldown}},
				}}
				cfg.RequestLog = fullLog
				m.SetConfig(cfg)
				m.SetRetryConfig(2, time.Second, 0)
				model := "gpt-6-sol"
				if strings.HasSuffix(tc.mode, "_direct") {
					model = "gpt-image-2"
				}
				baseURL := server.URL
				payload := []byte(`{"model":"gpt-6-sol","input":"hello"}`)
				if overridden {
					payload = []byte(`{"model":"gpt-6-sol","input":"hello","access_programs":{"cyber":"standard"}}`)
				}
				wantCalls := int32(1)
				if redial {
					wantCalls = 2 // the first socket fails before the request can be written
					testWebsocketWritePayloadHook = func(conn *websocket.Conn) {
						writes.Add(1)
						_ = conn.SetWriteDeadline(time.Now().Add(-time.Second))
					}
					t.Cleanup(func() { testWebsocketWritePayloadHook = nil })
				}
				if redial || wsFrame || strings.HasPrefix(tc.mode, "ws_") || tc.mode == "override_handshake" || strings.HasPrefix(tc.mode, "truncated_ws") {
					exec := NewCodexWebsocketsExecutor(cfg)
					m.RegisterExecutor(exec)
					t.Cleanup(func() { exec.CloseExecutionSession(t.Name()) })
				} else {
					if compressed {
						cfg.Codex.UpstreamRequestCompression = true
						payload = codexCompressionPayload()
						baseURL = ""
						ctx = daybreakLocalTransport(ctx, server)
					}
					m.RegisterExecutor(NewCodexExecutor(cfg))
				}
				for _, id := range []string{t.Name() + "-a", t.Name() + "-b"} {
					auth := codexOAuthTestAuth(baseURL)
					if checkAccount {
						auth.Metadata["account_id"] = outgoingAccount
					}
					if overridden {
						auth.Metadata["account_id"] = "fixture"
						auth.Attributes["header:ChatGPT-Account-ID"] = "different"
						if tc.mode == "override_token" {
							delete(auth.Attributes, "header:ChatGPT-Account-ID")
							auth.Attributes["header:Authorization"] = "Bearer different"
						}
					}
					if tc.mode == "nested" || outer {
						auth = codexSIWCAuthForUpdateTest(baseURL)
					}
					auth.ID = id
					registerDaybreakAuth(t, m, auth, model)
				}
				req := cliproxyexecutor.Request{Model: model, Payload: payload}
				opts := cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIResponse, Stream: stream, Metadata: map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: t.Name()}}
				if strings.Contains(tc.mode, "_hosted") || strings.HasSuffix(tc.mode, "_direct") {
					req.Payload = fmt.Appendf(nil, `{"model":%q,"prompt":"fixture"}`, model)
					opts = codexOpenAIImageTestOptions(codexImagesGenerationsPath, stream)
				}
				if strings.HasSuffix(tc.mode, "_compact") {
					opts.Alt = "responses/compact"
				}
				if outer {
					opts.Headers = http.Header{"User-Agent": {"codex_cli_rs/0.178.0"}}
				}
				response, err := daybreakExecute(t, ctx, m, req, opts)
				if strings.Contains(response, "sensitive-fixture") || (tc.mode == "split_sse_direct" && response != "") {
					t.Error("challenge bytes reached the client")
				}
				if calls.Load() != wantCalls || (redial && writes.Load() != 1) || err == nil || coreauth.IsDaybreakHardwareKeyError(err) == incomplete {
					t.Errorf("calls=%d, expected a terminal policy rejection", calls.Load())
				}
				logged := string(capture.RenderAPIRequests()) + string(capture.RenderAPIResponse())
				if fullLog {
					for _, key := range []string{"API_REQUEST", "API_RESPONSE", "API_WEBSOCKET_TIMELINE"} {
						value, _ := ginCtx.Get(key)
						raw, _ := value.([]byte)
						logged += string(raw)
					}
				}
				if !wsFrame && !strings.Contains(logged, "safe-request-reference") {
					t.Error("missing ordinary response header in capture")
				}
				if strings.Contains(logged, outgoingAccount) {
					t.Error("diagnostics exposed the outgoing account identifier")
				}
				wantMessage, wantCode := "hardware key", "cyberPolicy"
				if incomplete {
					wantMessage, wantCode = "incomplete", "incomplete_policy_response"
				}
				if strings.Contains(logged, "sensitive-fixture") || !strings.Contains(logged, wantMessage) {
					t.Error("diagnostics must record only safe challenge guidance")
				}
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
				handlers.NewBaseAPIHandlers(nil, nil).WriteErrorResponse(c, &interfaces.ErrorMessage{StatusCode: status, Error: err})
				body := rec.Body.String()
				if strings.Contains(body, "sensitive-fixture") || !strings.Contains(body, wantMessage) || !strings.Contains(body, wantCode) {
					t.Error("public error must contain only safe hardware-key guidance")
				}
				first, _ := m.GetByID(t.Name() + "-a")
				second, _ := m.GetByID(t.Name() + "-b")
				if first.DaybreakKeyRequired != (!incomplete && tc.mode != "nested" && !overridden && tc.mode != "outer_replaced") || second.DaybreakKeyRequired || first.Unavailable || first.RequiresSignIn || first.RejectedAccessToken != "" || !first.NextRetryAfter.IsZero() {
					t.Fatal("step-up did not stay on the originating account or rejected its grant")
				}
			})
		}
	}
}

func TestCodexDaybreakCompletionsPreserveStandard(t *testing.T) {
	server, captured, _ := newCodexHostedImageTestServer(t, "http")
	cfg := &config.Config{}
	m := coreauth.NewManager(nil, nil, nil)
	m.SetConfig(cfg)
	m.RegisterExecutor(NewCodexExecutor(cfg))
	registerDaybreakAuth(t, m, daybreakTestAuth(t, server.URL), "gpt-6-sol")
	h := openai.NewOpenAIAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, m))
	router := gin.New()
	router.POST("/v1/chat/completions", h.ChatCompletions)
	router.POST("/v1/completions", h.Completions)
	for _, tc := range []struct{ path, field string }{{"/v1/chat/completions", "input"}, {"/v1/completions", "prompt"}} {
		for _, stream := range []bool{false, true} {
			body := fmt.Sprintf(`{"model":"gpt-6-sol",%q:"hello","stream":%t,"access_programs":{"cyber":"standard"}}`, tc.field, stream)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest("POST", tc.path, strings.NewReader(body)))
			if rec.Code != http.StatusOK || len(captured) != 1 {
				t.Fatalf("%s stream=%v: status=%d calls=%d", tc.path, stream, rec.Code, len(captured))
			}
			if got := ojson.GetBytes((<-captured).body, "access_programs.cyber").String(); got != "standard" {
				t.Errorf("%s stream=%v: got %q, want standard", tc.path, stream, got)
			}
		}
	}
}

func TestCodexDaybreakRequestTransports(t *testing.T) {
	for _, transport := range []string{"http", "websocket"} {
		for _, stream := range []bool{false, true} {
			for _, tc := range []struct {
				name, model, explicit, want              string
				off, filter, unknown                     bool
				overrideGrant, deny, siwc, catalogDenied bool
			}{
				{name: "blue", want: "daybreak_blue"},
				{name: "standard", explicit: "standard", want: "standard"},
				{name: "chat_standard", explicit: "standard", want: "standard"},
				{name: "disabled", off: true},
				{name: "no_discovery", unknown: true},
				{name: "nested_automatic", siwc: true},
				{name: "nested_specialist", siwc: true, model: "gpt-6-cyber", deny: true},
				{name: "nested_client_pending", siwc: true, unknown: true, explicit: "daybreak_blue", want: "daybreak_blue"},
				{name: "nested_client", siwc: true, explicit: "daybreak_blue", want: "daybreak_blue"},
				{name: "nested_client_denied", siwc: true, catalogDenied: true, explicit: "daybreak_blue", want: "daybreak_blue"},
				{name: "nested_rule_pending", siwc: true, unknown: true, want: "daybreak_blue"},
				{name: "nested_rule", siwc: true, want: "daybreak_blue"},
				{name: "nested_rule_denied", siwc: true, catalogDenied: true, want: "daybreak_blue"},
				{name: "unsupported", model: "gpt-6.3-astra"},
				{name: "specialist", model: "gpt-6-cyber"},
				{name: "specialist_without_discovery", model: "gpt-6-cyber", unknown: true, deny: true},
				{name: "operator_filter", filter: true},
				{name: "model_override"},
				{name: "model_override_raw"},
				{name: "model_override_conditional", deny: true},
				{name: "model_override_unmatched", want: "daybreak_blue"},
				{name: "model_override_eligible", want: "daybreak_blue"},
				{name: "model_override_standard", explicit: "standard", want: "standard"},
				{name: "model_override_program", want: "standard"},
				{name: "model_override_default_program", want: "daybreak_blue"},
				{name: "chat_standard_with_default", explicit: "standard", want: "standard"},
				{name: "chat_standard_with_default_pending", explicit: "standard", want: "standard", unknown: true},
				{name: "other_account", overrideGrant: true, deny: true},
				{name: "other_bearer", overrideGrant: true, deny: true},
				{name: "other_specialist_account", model: "gpt-6-cyber", off: true, overrideGrant: true, deny: true},
				{name: "other_standard_account", explicit: "standard", want: "standard", overrideGrant: true},
			} {
				t.Run(fmt.Sprintf("%s/stream=%v/%s", transport, stream, tc.name), func(t *testing.T) {
					server, captured, calls := newCodexHostedImageTestServer(t, transport)
					cfg := &config.Config{}
					if tc.filter {
						cfg.Payload.Filter = []config.PayloadFilterRule{{Models: []config.PayloadModelRule{{Name: "*"}}, Params: []string{"access_programs.cyber"}}}
					}
					if strings.HasPrefix(tc.name, "model_override") {
						params := map[string]any{"model": "gpt-6.3-astra"}
						selector := config.PayloadModelRule{Name: "*"}
						switch tc.name {
						case "model_override_program":
							params["access_programs.cyber"] = "standard"
						case "model_override_eligible":
							params["model"] = "gpt-5.4"
						case "model_override_unmatched":
							selector.Exist = []string{"absent"}
						case "model_override_conditional":
							selector.Exist = []string{"input"}
						case "model_override_raw":
							params["model"] = `"gpt-6.3-astra"`
						}
						rule := config.PayloadRule{Models: []config.PayloadModelRule{selector}, Params: params}
						if tc.name == "model_override_raw" {
							cfg.Payload.OverrideRaw = []config.PayloadRule{rule}
						} else {
							cfg.Payload.Override = []config.PayloadRule{rule}
						}
						cfg.Payload.Filter = []config.PayloadFilterRule{{
							Models: []config.PayloadModelRule{{Name: "*", NotExist: []string{"access_programs.cyber"}}},
							Params: []string{"probe_marker"},
						}}
					}
					if strings.HasPrefix(tc.name, "nested_rule") || tc.name == "model_override_default_program" || strings.HasPrefix(tc.name, "chat_standard_with_default") {
						cfg.Payload.Default = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "*"}}, Params: map[string]any{"access_programs.cyber": "daybreak_blue"}}}
					}
					var exec coreauth.ProviderExecutor = NewCodexExecutor(cfg)
					if transport == "websocket" {
						exec = NewCodexWebsocketsExecutor(cfg)
					}
					auth := daybreakTestAuth(t, server.URL)
					if tc.siwc {
						auth.Metadata["use_siwc"] = true
						auth.Metadata["siwc"] = codexSIWCAuthForUpdateTest(server.URL).Metadata["siwc"]
						if tc.catalogDenied {
							auth.CodexCatalog = &coreauth.CodexCatalog{}
						}
					}
					auth.Metadata["daybreak_blue"] = !tc.off
					if tc.overrideGrant {
						if tc.name == "other_bearer" {
							auth.Attributes["header:Authorization"] = "Bearer different"
						} else {
							auth.Attributes["header:ChatGPT-Account-ID"] = "different"
						}
					}
					if tc.unknown {
						auth.CodexCatalog = nil
					}
					model := tc.model
					if model == "" {
						model = "gpt-6-sol"
					}
					doc := ojson.NewDocString(`{"input":"Reply with READY","access_programs":{"other":"keep"},"probe_marker":true}`)
					_ = doc.Set("model", model)
					if tc.explicit != "" {
						_ = doc.Set("access_programs.cyber", tc.explicit)
					}
					req := cliproxyexecutor.Request{Model: model, Payload: doc.Bytes()}
					opts := cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIResponse, Stream: stream}
					if strings.HasPrefix(tc.name, "chat_standard") {
						opts.SourceFormat = translator.FormatOpenAI
						req.Payload = []byte(`{"model":"gpt-6-sol","messages":[{"role":"user","content":"Reply READY"}],"access_programs":{"cyber":"standard"}}`)
					}
					var errExec error
					if stream {
						var res *cliproxyexecutor.StreamResult
						res, errExec = exec.ExecuteStream(t.Context(), auth, req, opts)
						if res != nil && errExec == nil {
							_, errExec = drainChunks(res)
						}
					} else {
						_, errExec = exec.Execute(t.Context(), auth, req, opts)
					}
					if tc.deny {
						if errExec == nil || !strings.Contains(errExec.Error(), "catalog") || calls.Load() != 0 {
							t.Fatalf("mismatched credential: calls=%d, err=%v", calls.Load(), errExec)
						}
						return
					}
					if errExec != nil {
						t.Fatal(errExec)
					}
					if calls.Load() != 1 {
						t.Fatalf("upstream calls = %d", calls.Load())
					}
					upstream := <-captured
					if tc.siwc && upstream.headers.Get("Authorization") != "Bearer "+codexSIWCAccessToken(auth) {
						t.Error("wrong nested credential")
					}
					body := upstream.body
					if strings.HasPrefix(tc.name, "model_override") {
						wantModel := "gpt-6.3-astra"
						if tc.name == "model_override_unmatched" {
							wantModel = model
						} else if tc.name == "model_override_eligible" {
							wantModel = "gpt-5.4"
						}
						if ojson.GetBytes(body, "model").String() != wantModel || ojson.GetBytes(body, "probe_marker").Exists() != (tc.want != "") {
							t.Fatal("model override and conditional filter disagree with the transmitted program")
						}
					}
					if got := ojson.GetBytes(body, "access_programs.cyber"); got.String() != tc.want || (tc.want == "" && got.Exists()) {
						t.Fatalf("access_programs = %s, want cyber=%q", ojson.GetBytes(body, "access_programs").Raw, tc.want)
					}
					if !strings.HasPrefix(tc.name, "chat_standard") && ojson.GetBytes(body, "access_programs.other").String() != "keep" {
						t.Fatal("sibling program was lost")
					}
				})
			}
		}
	}
}

func TestCodexDaybreakDoesNotChangeDirectImages(t *testing.T) {
	// Only hosted images use an eligible mainline model via /responses.
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil || r.URL.Path != codexDirectImagesGenerations || ojson.GetBytes(body, "access_programs").Exists() {
			t.Error("direct image request received a Codex access program")
		}
		_, _ = w.Write([]byte(`{"data":[{"b64_json":"AA=="}]}`))
	}))
	defer server.Close()
	auth := daybreakTestAuth(t, server.URL)
	req := cliproxyexecutor.Request{Model: "gpt-image-2", Payload: []byte(`{"model":"gpt-image-2","prompt":"fixture"}`)}
	if _, err := NewCodexExecutor(&config.Config{}).Execute(t.Context(), auth, req, codexOpenAIImageTestOptions(codexImagesGenerationsPath, false)); err != nil || calls.Load() != 1 {
		t.Fatalf("direct image request: calls=%d err=%v", calls.Load(), err)
	}
}

func TestCodexDaybreakRevalidatesCompressionRetry(t *testing.T) {
	for _, change := range []string{"off", "revoked", "specialist", "replacement", "client_blue", "rule_blue", "other_grant"} {
		modes := []string{"execute", "stream", "compact"}
		if change == "off" || change == "other_grant" {
			modes = append(modes, "hosted_image", "hosted_image_stream")
		}
		for _, mode := range modes {
			t.Run(change+"/"+mode, func(t *testing.T) {
				cfg := codexCompressionConfig()
				model := "gpt-5.4"
				if change == "specialist" {
					model = "gpt-6-cyber"
				}
				doc := ojson.NewDoc(codexCompressionPayload())
				_ = doc.Set("model", model)
				hostedImage := strings.HasPrefix(mode, "hosted_image")
				if hostedImage {
					cfg.GPTImage2BaseModel = model
					_ = doc.Set("prompt", strings.Repeat("compressible fixture ", 500))
				}
				if change == "client_blue" {
					_ = doc.Set("access_programs.cyber", "daybreak_blue")
				}
				if change == "rule_blue" {
					cfg.Payload.Default = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "*"}}, Params: map[string]any{"access_programs.cyber": "daybreak_blue"}}}
				}
				m := coreauth.NewManager(nil, nil, nil)
				m.SetConfig(cfg)
				m.RegisterExecutor(NewCodexExecutor(cfg))
				auth := daybreakTestAuth(t, "")
				if change == "other_grant" {
					auth.Attributes = map[string]string{"header:Authorization": "Bearer other"}
				}
				registerDaybreakAuth(t, m, auth, model)
				var calls atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if calls.Add(1) == 1 {
						if r.Header.Get("Content-Encoding") != "zstd" {
							t.Error("first request was not compressed")
						}
						_, _, errEdit := m.Modify(t.Context(), auth.ID, 0, func(a *coreauth.Auth) error {
							switch change {
							case "replacement":
								a.Metadata["account_id"] = "second"
							case "revoked", "specialist":
								a.CodexCatalog = &coreauth.CodexCatalog{}
							default:
								a.Metadata["daybreak_blue"] = false
							}
							return nil
						})
						if errEdit != nil {
							t.Error(errEdit)
						}
						w.WriteHeader(http.StatusUnsupportedMediaType)
						return
					}
					if mode == "compact" {
						_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","status":"completed","output":[]}`))
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("data: " + codexCompletedEventBody + "\n\n"))
				}))
				defer server.Close()
				ctx := daybreakLocalTransport(t.Context(), server)
				req := cliproxyexecutor.Request{Model: model, Payload: doc.Bytes()}
				opts := cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIResponse, Stream: mode == "stream"}
				if hostedImage {
					opts = codexOpenAIImageTestOptions(codexImagesGenerationsPath, mode == "hosted_image_stream")
				}
				if mode == "compact" {
					opts.Alt = "responses/compact"
				}
				_, err := daybreakExecute(t, ctx, m, req, opts)
				if change == "other_grant" {
					if calls.Load() != 0 || err == nil || !strings.Contains(err.Error(), "catalog") {
						t.Fatal("request sent despite a mismatched final authorization header")
					}
				} else if change == "client_blue" || change == "rule_blue" {
					if calls.Load() != 2 || err != nil {
						t.Fatalf("explicit program was treated as automatic: calls=%d err=%v", calls.Load(), err)
					}
				} else if calls.Load() != 1 || err == nil || !strings.Contains(err.Error(), "catalog") {
					t.Fatalf("expected stale retry to stop: calls=%d err=%v", calls.Load(), err)
				}
			})
		}
	}
}
