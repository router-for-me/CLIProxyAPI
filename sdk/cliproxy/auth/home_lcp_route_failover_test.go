package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// failover429Err is an upstream 429 rate_limit_error from one credential.
type failover429Err struct{}

func (failover429Err) Error() string   { return `{"type":"error","error":{"type":"rate_limit_error"}}` }
func (failover429Err) StatusCode() int { return http.StatusTooManyRequests }

// failover429Dispatcher is a minimal Home: it honours pinned_auth_id and excluded auth IDs and
// otherwise hands out the first credential of the pool that is not excluded.
type failover429Dispatcher struct {
	homeVertexDispatchStub
	pool     []string
	cooling  map[string]bool
	pinned   []string
	excluded [][]string
	mu2      sync.Mutex
}

func (d *failover429Dispatcher) RPopAuthWithSessionHierarchy(_ context.Context, _ string, _ string, _ string, _ http.Header, _ int, _ string, _ *int, excluded []string, pinned string) ([]byte, error) {
	d.mu2.Lock()
	defer d.mu2.Unlock()
	d.pinned = append(d.pinned, pinned)
	d.excluded = append(d.excluded, slices.Clone(excluded))
	pick := ""
	if pinned != "" {
		if d.cooling[pinned] {
			// What Home answers when its only candidate is cooling down.
			return nil, errors.New("model_cooldown: All credentials for model gemini-2.5-pro are cooling down")
		}
		pick = pinned
	} else {
		for _, id := range d.pool {
			if !slices.Contains(excluded, id) && !d.cooling[id] {
				pick = id
				break
			}
		}
	}
	if pick == "" {
		return nil, errors.New("no auth available")
	}
	return json.Marshal(homeAuthDispatchResponse{Auth: Auth{ID: pick, Provider: "vertex", Status: StatusActive}})
}

// A session bound to credential A gets a 429 on A while credential B is healthy. With the default
// session-affinity-rebind-on (any) the request must be retried on B, and the next turn must not be
// pinned to A.
func TestHomeLCPSessionFailsOverAfter429(t *testing.T) {
	selector := NewSessionAffinitySelector(&RoundRobinSelector{})
	defer selector.Stop()
	manager := NewManager(nil, selector, nil)
	manager.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
	dispatcher := &failover429Dispatcher{pool: []string{"cred-a", "cred-b"}, cooling: map[string]bool{}}
	manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)

	var mu sync.Mutex
	limited := map[string]bool{}
	var executed []string
	manager.RegisterExecutor(&homeCaptureExecutor{
		schedulerTestExecutor: schedulerTestExecutor{provider: "vertex"},
		onExecute: func(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			mu.Lock()
			defer mu.Unlock()
			executed = append(executed, auth.ID)
			if limited[auth.ID] {
				// Home learns about the cooldown from the failed attempt.
				dispatcher.mu2.Lock()
				dispatcher.cooling[auth.ID] = true
				dispatcher.mu2.Unlock()
				return cliproxyexecutor.Response{}, failover429Err{}
			}
			return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
		},
	})

	turn := func(n int) error {
		contents := `{"role":"user","parts":[{"text":"first"}]}`
		for i := 1; i < n; i++ {
			contents += `,{"role":"model","parts":[{"text":"ack"}]},{"role":"user","parts":[{"text":"next"}]}`
		}
		_, err := manager.Execute(t.Context(), []string{"home"}, cliproxyexecutor.Request{
			Model:   "gemini-2.5-pro",
			Payload: []byte(`{"contents":[` + contents + `]}`),
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatGemini,
			Headers:      http.Header{"Authorization": {"Bearer caller-a"}},
		})
		return err
	}

	// Turns 1-2: the session settles on cred-a.
	for n := 1; n <= 2; n++ {
		if err := turn(n); err != nil {
			t.Fatalf("turn %d: %v", n, err)
		}
	}
	if executed[len(executed)-1] != "cred-a" {
		t.Fatalf("session did not settle on cred-a: executed=%v pins=%v", executed, dispatcher.pinned)
	}

	// cred-a is now rate limited upstream; Home marks it cooling after the first 429.
	mu.Lock()
	limited["cred-a"] = true
	mu.Unlock()

	// Turn 3 hits the 429 on cred-a and must be retried on cred-b. Turn 4 must not be pinned to cred-a.
	err3 := turn(3)
	start4 := len(dispatcher.pinned)
	err4 := turn(4)
	t.Logf("executed=%v pins=%v excluded=%v", executed, dispatcher.pinned, dispatcher.excluded)
	if !slices.Contains(executed, "cred-b") {
		t.Errorf("cred-b was never tried")
	}
	if err3 != nil {
		t.Errorf("turn 3 (429 on bound credential, healthy credential available) failed: %v", err3)
	}
	if err4 != nil {
		t.Errorf("turn 4 failed: %v", err4)
	}
	for _, p := range dispatcher.pinned[start4:] {
		if p == "cred-a" {
			t.Errorf("turn 4 was pinned to the rate-limited credential cred-a")
		}
	}
}
