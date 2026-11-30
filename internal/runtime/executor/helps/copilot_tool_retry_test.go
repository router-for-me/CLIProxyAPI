package helps

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCopilotToolRetryConcurrent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var router CopilotAutoRouter
		plan := &CopilotAutoPlan{tools: &copilotToolHistory{}, turn: CopilotTurn{interaction: uuid.New()}}
		req := cliproxyexecutor.Request{Payload: []byte(`{"result":"blue"}`)}
		opts := cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAI}
		begin := func(ctx context.Context) (*CopilotToolReply, func(*CopilotToolReply), error) {
			return router.BeginToolRetry(ctx, plan, req, opts, false)
		}
		_, finish, err := begin(t.Context())
		if finish == nil || err != nil {
			t.Fatalf("first attempt did not acquire the request: %v", err)
		}
		waiter, cancel := context.WithCancel(t.Context())
		go func() {
			if _, owner, errWait := begin(waiter); owner != nil || !errors.Is(errWait, context.Canceled) {
				t.Errorf("canceled waiter acquired the request or returned the wrong error: %v", errWait)
			}
		}()
		synctest.Wait()
		cancel()
		synctest.Wait()

		want := &CopilotToolReply{Response: cliproxyexecutor.Response{Payload: []byte("tool B")}}
		var owners, replays atomic.Int32
		for range 4 {
			go func() {
				reply, publish, errBegin := begin(t.Context())
				switch {
				case errBegin != nil:
					t.Errorf("waiting on a failed attempt: %v", errBegin)
				case publish != nil:
					owners.Add(1)
					publish(want)
				case reply != want:
					t.Error("waiter received a different tool reply")
				default:
					replays.Add(1)
				}
			}()
		}
		synctest.Wait()
		if owners.Load() != 0 || replays.Load() != 0 {
			t.Fatal("a waiter bypassed the in-flight request")
		}
		finish(nil)
		synctest.Wait()
		if owners.Load() != 1 || replays.Load() != 3 {
			t.Fatalf("after the failed attempt: owners=%d, replays=%d", owners.Load(), replays.Load())
		}
	})
}

func TestCopilotToolRetryEviction(t *testing.T) {
	var router CopilotAutoRouter
	plan := &CopilotAutoPlan{tools: &copilotToolHistory{}, turn: CopilotTurn{interaction: uuid.New()}}
	begin := func(n int) (*CopilotToolReply, func(*CopilotToolReply), error) {
		req := cliproxyexecutor.Request{Payload: fmt.Appendf(nil, `{"result":%d}`, n)}
		return router.BeginToolRetry(t.Context(), plan, req, cliproxyexecutor.Options{}, false)
	}
	for i := range 129 {
		_, finish, err := begin(i)
		if err != nil || finish == nil {
			t.Fatalf("request %d did not acquire a new entry: %v", i, err)
		}
		finish(&CopilotToolReply{Response: cliproxyexecutor.Response{Payload: []byte("ok")}})
	}
	_, owner, err := begin(0)
	var status copilot.AutoSelectionError
	if owner != nil || !errors.As(err, &status) || status.StatusCode() != http.StatusConflict {
		t.Fatalf("evicted request could execute again or returned the wrong error: %v", err)
	}
	if reply, finish, err := begin(128); reply == nil || finish != nil || err != nil {
		t.Fatalf("most recent reply was not retained: %v", err)
	}
}
