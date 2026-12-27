package cliproxy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
)

type copilotDeliveryLinksKV struct {
	kvstore.KVClient
	fail     bool
	attempts atomic.Int32
}

func (s *copilotDeliveryLinksKV) KVCompareAndSwap(ctx context.Context, key string, expected []byte, exists bool, value []byte, ttl time.Duration) (bool, error) {
	if strings.HasPrefix(key, "copilot:fusion:v1:link:") {
		s.attempts.Add(1)
		if s.fail {
			return false, errors.New("fixture link write failed")
		}
	}
	return s.KVClient.KVCompareAndSwap(ctx, key, expected, exists, value, ttl)
}

func TestCopilotHomeResponsesTerminalAfterBindingPublication(t *testing.T) {
	for _, finish := range []string{"stop", "length"} {
		for _, failLinks := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/fail_links=%t", finish, failLinks), func(t *testing.T) {
				backend, errOpen := kvstore.OpenBoltStore(filepath.Join(t.TempDir(), "home-kv.db"))
				if errOpen != nil {
					t.Fatal(errOpen)
				}
				store := &copilotDeliveryLinksKV{KVClient: backend, fail: failLinks}
				previous := kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) { return store, true, nil })
				t.Cleanup(func() {
					kvstore.RegisterHomeProvider(previous)
					if errClose := backend.Close(); errClose != nil {
						t.Error(errClose)
					}
				})

				var selections, inferences atomic.Int32
				textRead := make(chan struct{})
				var releaseText sync.Once
				defer releaseText.Do(func() { close(textRead) })
				h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
					if c.path == "/auto" {
						selections.Add(1)
						fmt.Fprint(w, copilotAutoSelection(autoChatModel, copilot.Chat, "token", time.Now().Add(time.Hour), ""))
						return
					}
					if inferences.Add(1) == 1 {
						w.Header().Set("Content-Type", "text/event-stream")
						fmt.Fprintf(w, "data: {\"id\":\"chat\",\"model\":%q,\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":null}]}\n\n", autoChatModel)
						w.(http.Flusher).Flush()
						// The client must receive text before the upstream can finish.
						select {
						case <-textRead:
						case <-c.ctx.Done():
							return
						}
						fmt.Fprintf(w, "data: {\"id\":\"chat\",\"model\":%q,\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":%q}]}\n\ndata: [DONE]\n\n", autoChatModel, finish)
						return
					}
					history := c.body.Get("messages").Raw
					first, answer, next := strings.Index(history, "first question"), strings.Index(history, `"ok"`), strings.Index(history, "second question")
					if c.path != copilot.Chat || !(first >= 0 && first < answer && answer < next) {
						t.Errorf("continuation lost its Chat route or replay: %s %s", c.path, history)
					}
					writeCopilotAutoInference(w, c)
				})
				account := h.addAccount("home")
				auth, _ := h.manager.GetByID(account)
				reply := ojson.NewDocString(`{"request_retry":0}`)
				_ = reply.Set("auth", auth)
				_ = reply.Set("model", copilot.FusionStandardModel)
				_ = reply.Set("user_api_key", "home-caller")
				_ = reply.Set("copilot_catalog", auth.CopilotCatalog.SnapshotForDispatch(account, auth.Metadata["base_url"].(string), copilot.FusionStandardModel, time.Now()))
				h.cfg.Home.Enabled = true
				h.manager.SetConfig(h.cfg)
				h.manager.PublishHomeDispatch(fusionHomeDispatch(reply.Bytes()), executionregistry.New(), 1)
				server := httptest.NewServer(h.handler)
				t.Cleanup(server.Close)

				doc := ojson.NewDocString(`{"model":"copilot/fusion-standard","stream":true,"input":"first question"}`)
				req, errRequest := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/v1/responses", bytes.NewReader(doc.Bytes()))
				if errRequest != nil {
					t.Fatal(errRequest)
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Test-Account", account)
				req.Header.Set("X-Test-Caller", "home-caller")
				req.Header.Set("X-Session-Id", "home-session")
				resp, errDo := server.Client().Do(req)
				if errDo != nil {
					t.Fatal(errDo)
				}
				defer func() {
					if errClose := resp.Body.Close(); errClose != nil {
						t.Error(errClose)
					}
				}()
				var transcript strings.Builder
				var deltas, terminals, failures int
				scanner := bufio.NewScanner(resp.Body)
				for scanner.Scan() {
					line := scanner.Text()
					transcript.WriteString(line + "\n")
					data, ok := strings.CutPrefix(line, "data:")
					if !ok {
						continue
					}
					if !ojson.Valid(data) {
						t.Fatalf("invalid stream JSON: %s", data)
					}
					event := ojson.Parse(data)
					switch event.Get("type").String() {
					case "response.output_text.delta":
						deltas++
						if event.Get("delta").String() != "ok" {
							t.Fatalf("text delta = %s", data)
						}
						releaseText.Do(func() { close(textRead) })
					case "response.completed", "response.incomplete":
						terminals++
						if failLinks {
							t.Fatalf("terminal exposed despite failed binding publication: %s", data)
						}
						wantType := "response.completed"
						if finish == "length" {
							wantType = "response.incomplete"
						}
						id := event.Get("response.id").String()
						if event.Get("type").String() != wantType || id == "" || deltas != 1 || store.attempts.Load() == 0 {
							t.Fatalf("unexpected terminal or missing publication: %s", data)
						}
						// Continue immediately on the terminal, without draining or closing the first stream.
						next := ojson.NewDocString(`{"model":"copilot/fusion-standard","input":"second question"}`)
						_ = next.Set("previous_response_id", id)
						out := h.request("/v1/responses", account, "home-caller", "home-session", "", next.Bytes())
						if out.Code != http.StatusOK || ojson.GetBytesNoCopy(out.Body.Bytes(), "output.0.content.0.text").String() != "ok" {
							t.Fatalf("terminal was not immediately continuable: HTTP %d %s", out.Code, out.Body)
						}
					case "error", "response.failed":
						failures++
					}
				}
				if errScan := scanner.Err(); errScan != nil {
					t.Fatal(errScan)
				}
				if resp.StatusCode != http.StatusOK || deltas != 1 || selections.Load() != 1 {
					t.Fatalf("HTTP %d, deltas=%d, selections=%d: %s", resp.StatusCode, deltas, selections.Load(), transcript.String())
				}
				if failLinks {
					if terminals != 0 || failures != 1 || store.attempts.Load() != 1 || inferences.Load() != 1 || !strings.Contains(transcript.String(), "continuation state is temporarily unavailable") {
						t.Fatalf("publication failure was not propagated once: attempts=%d, inferences=%d, %s", store.attempts.Load(), inferences.Load(), transcript.String())
					}
				} else if terminals != 1 || failures != 0 || inferences.Load() != 2 {
					t.Fatalf("successful stream: terminals=%d, failures=%d, inferences=%d, %s", terminals, failures, inferences.Load(), transcript.String())
				}
			})
		}
	}
}
