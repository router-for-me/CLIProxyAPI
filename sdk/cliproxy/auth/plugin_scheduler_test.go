package auth

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type chainedScheduler struct{ *fakePluginScheduler }

func (*chainedScheduler) SchedulerWantsAllPriorityCandidates() bool { return true }

func TestPluginSchedulerPlanScopeAndValidation(t *testing.T) {
	high := &Auth{ID: "highest", Provider: "A", Attributes: map[string]string{"priority": "2", "api_key": "secret"}}
	low := &Auth{ID: "lower", Provider: "B"}
	const key = cliproxyexecutor.SelectionIDMetadataKey
	opts := cliproxyexecutor.Options{Metadata: map[string]any{key: "original"}}
	req := PluginSchedulerRequest{Candidates: []*Auth{nil, low, high}, Provider: "mixed", Providers: []string{" A ", "a", "B"}, Options: opts}
	plugin := &fakePluginScheduler{handled: true, resp: pluginapi.SchedulerPickResponse{Handled: true, AuthID: low.ID}}
	plan := NewPluginSchedulerPlan(plugin)
	plugin.acrossPriorities = true
	ignored, err := plan.Pick(t.Context(), req)
	if err != nil || ignored.Auth != nil || ignored.SelectionID != "" || len(plugin.requests) != 1 {
		t.Fatalf("out-of-tier pick: %+v, %v", ignored, err)
	}
	received := plugin.requests[0]
	if len(received.Candidates) != 1 || received.Candidates[0].ID != high.ID || received.Candidates[0].Attributes["api_key"] != "" || received.Provider != "" || !slices.Equal(received.Providers, []string{"a", "b"}) {
		t.Fatal("incorrect plugin candidate projection")
	}
	plugin.acrossPriorities = false
	plan = NewPluginSchedulerPlan(&chainedScheduler{plugin})
	selected, errPick := plan.Pick(t.Context(), req)
	if errPick != nil || !plan.AllPriorities || selected.Auth != low || selected.SelectionID == "" || selected.SelectionID != plugin.requests[1].Options.Metadata[key] || opts.Metadata[key] != "original" {
		t.Fatalf("chained scheduler failed: %v", errPick)
	}
	plugin.resp = pluginapi.SchedulerPickResponse{Handled: true, DelegateBuiltin: pluginapi.SchedulerBuiltinFillFirst, ExcludeCandidates: []string{" highest ", "highest", ""}}
	delegation, errDelegate := plan.Pick(t.Context(), req)
	if _, ok := delegation.Excluded[high.ID]; errDelegate != nil || !ok || len(delegation.Excluded) != 1 || delegation.DelegateBuiltin != pluginapi.SchedulerBuiltinFillFirst || delegation.SelectionID == "" {
		t.Fatal("invalid delegation")
	}
}

func TestPluginSchedulerPlanCancellationAndRejection(t *testing.T) {
	req := PluginSchedulerRequest{Candidates: []*Auth{{ID: "one"}}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	plugin := &fakePluginScheduler{pick: func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
		cancel()
		return pluginapi.SchedulerPickResponse{Handled: true, AuthID: "one"}, true, nil
	}}
	plan := NewPluginSchedulerPlan(plugin)
	if d, err := plan.Pick(ctx, req); !errors.Is(err, context.Canceled) || d.SelectionID != "" || d.Auth != nil {
		t.Fatal("accepted pick after cancellation")
	}
	plugin.pick = nil
	plugin.handled = true
	plugin.resp = pluginapi.SchedulerPickResponse{Handled: true, Reject: true, RejectHTTPStatus: 429, RejectRetryAfterSeconds: 60, RejectBody: []byte(`{ "reason": "busy" }`)}
	d, err := plan.Pick(t.Context(), req)
	var details interface {
		StatusCode() int
		ResponseBody() []byte
		RetryAfter() *time.Duration
	}
	if d.SelectionID != "" || !isSchedulerRejectError(err) || !HasExplicitSchedulerHTTPStatus(err) || !errors.As(err, &details) || details.StatusCode() != 429 || string(details.ResponseBody()) != `{"reason":"busy"}` || details.RetryAfter() == nil || *details.RetryAfter() != time.Minute {
		t.Fatalf("missing rejection details: %v", err)
	}
	resp, ok := SchedulerRejectionDetails(err)
	if !ok || resp.RejectHTTPStatus != 429 || resp.RejectRetryAfterSeconds != 60 || resp.RejectCode != "auth_unavailable" || string(resp.RejectBody) != string(details.ResponseBody()) {
		t.Fatal("rejection lost fields")
	}
	resp.RejectBody[0] = 'x'
	if details.ResponseBody()[0] != '{' {
		t.Fatal("extracted response aliases original error")
	}
	implied := NewSchedulerRejection(pluginapi.SchedulerPickResponse{RejectRetryAfterSeconds: 1})
	resp, ok = SchedulerRejectionDetails(implied)
	if !ok || resp.RejectHTTPStatus != 0 || HasExplicitSchedulerHTTPStatus(NewSchedulerRejection(resp)) {
		t.Fatal("implicit status became explicit")
	}
	if _, found := SchedulerRejectionDetails(context.Canceled); found {
		t.Fatal("ordinary error classified as rejection")
	}
}
