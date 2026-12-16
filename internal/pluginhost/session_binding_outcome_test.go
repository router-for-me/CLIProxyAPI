package pluginhost

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type bindingObserverFunc func(context.Context, pluginapi.SessionBindingOutcome) error

func (f bindingObserverFunc) OnSessionBindingOutcome(ctx context.Context, outcome pluginapi.SessionBindingOutcome) error {
	return f(ctx, outcome)
}

func bindingAdvisorRecord(id, choice string, observer pluginapi.SessionBindingOutcomeObserver) capabilityRecord {
	return capabilityRecord{id: id, plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
		SessionBindingAdvisor: schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
			return pluginapi.SchedulerPickResponse{Handled: true, AuthID: choice}, nil
		}),
		SessionBindingOutcomeObserver: observer,
	}}}
}

func bindingAdviceRequest() pluginapi.SchedulerPickRequest {
	return pluginapi.SchedulerPickRequest{Provider: "mixed", Candidates: []pluginapi.SchedulerAuthCandidate{
		{ID: "a", Provider: "codex"}, {ID: "b", Provider: " Claude "},
	}}
}

func TestSessionBindingOutcomeOnlyForWinningAdvisorAfterRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		type key struct{}
		ctx, cancel := context.WithCancel(context.WithValue(t.Context(), key{}, "private"))
		defer cancel()
		unexpected := bindingObserverFunc(func(context.Context, pluginapi.SessionBindingOutcome) error {
			t.Error("notified a losing or retired advisor")
			return nil
		})
		invalid := bindingAdvisorRecord("invalid", "unknown", unexpected)
		invalid.priority = 10
		first := bindingAdvisorRecord("advisor", "a", unexpected)
		var got []pluginapi.SessionBindingOutcome
		replacement := bindingAdvisorRecord("advisor", "b", bindingObserverFunc(func(ctx context.Context, outcome pluginapi.SessionBindingOutcome) error {
			if ctx.Err() != nil || ctx.Value(key{}) != nil {
				t.Error("observer inherited the request context")
			}
			got = append(got, outcome)
			return nil
		}))
		replacement.version = "new"
		var host *Host
		first.plugin.Capabilities.SessionBindingAdvisor = schedulerFunc(func(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
			host.beginSchedulerReload(first.id)
			setHostSnapshotForTest(host, true, replacement)
			host.finishSchedulerReload(first.id)
			return pluginapi.SchedulerPickResponse{}, nil
		})
		host = newHostWithRecords(invalid, first)
		resp, report, err := host.AdviseSessionBindingWithOutcome(ctx, bindingAdviceRequest())
		if err != nil || !resp.Handled || resp.AuthID != "b" || report == nil {
			t.Fatalf("advice = %#v, reporter present = %t, err = %v", resp, report != nil, err)
		}
		cancel()
		report(pluginapi.SessionBindingSuperseded, "selection")
		report(pluginapi.SessionBindingApplied, "duplicate")
		synctest.Wait()
		want := pluginapi.SessionBindingOutcome{Provider: "claude", Result: pluginapi.SessionBindingSuperseded, SelectionID: "selection"}
		if len(got) != 1 || got[0] != want {
			t.Fatalf("outcomes = %#v, want only %#v", got, want)
		}
	})
}

func TestSessionBindingOutcomeOptionalAndBestEffort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newHostWithRecords(bindingAdvisorRecord("advisor", "b", nil))
		resp, report, err := host.AdviseSessionBindingWithOutcome(t.Context(), bindingAdviceRequest())
		if err != nil || !resp.Handled || report != nil {
			t.Fatalf("legacy advice = %#v, reporter present = %t, err = %v", resp, report != nil, err)
		}
		host = New()
		host.bindingOutcomeSlots = make(chan struct{}, 1)
		var finishNativeCall func()
		calls := 0
		record := bindingAdvisorRecord("advisor", "b", bindingObserverFunc(func(ctx context.Context, _ pluginapi.SessionBindingOutcome) error {
			calls++
			if calls == 1 {
				panic("observer failed")
			}
			finishNativeCall = claimPluginCallFinish(ctx)
			<-ctx.Done()
			return ctx.Err()
		}))
		host.RegisterPluginForTest(record.id, record.plugin)
		advise := func() func(string, string) {
			t.Helper()
			resp, report, err := host.AdviseSessionBindingWithOutcome(t.Context(), bindingAdviceRequest())
			if err != nil || !resp.Handled || report == nil {
				t.Fatalf("advice = %#v, reporter present = %t, err = %v", resp, report != nil, err)
			}
			return report
		}
		advise()(pluginapi.SessionBindingApplied, "")
		synctest.Wait()
		advise()(pluginapi.SessionBindingApplied, "")
		synctest.Wait()
		advise()(pluginapi.SessionBindingApplied, "overload")
		stale := advise()
		host.ShutdownAll()
		synctest.Wait()
		if finishNativeCall == nil || len(host.bindingOutcomeSlots) != 1 {
			t.Fatal("canceled observer released its slot before the native call finished")
		}
		finishNativeCall()
		stale(pluginapi.SessionBindingApplied, "stale")
		synctest.Wait()
		if calls != 2 || len(host.bindingOutcomeSlots) != 0 || len(host.bindingOutcomes) != 0 {
			t.Fatalf("got %d calls, want panic and canceled calls only, both fully released", calls)
		}
	})
}
