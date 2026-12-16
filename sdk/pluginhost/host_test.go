package pluginhost

import (
	"context"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestHostStartLoginNilSafe(t *testing.T) {
	var nilHost *Host
	resp, handled, err := nilHost.StartLogin(context.Background(), "test", "http://example.com", map[string]any{"key": "val"})
	if handled || err != nil || resp.State != "" {
		t.Fatalf("StartLogin on nil host = (%#v, %v, %v), want zero values", resp, handled, err)
	}

	emptyHost := &Host{}
	resp, handled, err = emptyHost.StartLogin(context.Background(), "test", "http://example.com", map[string]any{"key": "val"})
	if handled || err != nil || resp.State != "" {
		t.Fatalf("StartLogin on empty host = (%#v, %v, %v), want zero values", resp, handled, err)
	}
}

func TestHostSessionBindingAdvisorNilSafe(t *testing.T) {
	var nilHost *Host
	if nilHost.HasSessionBindingAdvisor() {
		t.Fatal("HasSessionBindingAdvisor on nil host = true, want false")
	}
	resp, handled, errAdvise := nilHost.AdviseSessionBinding(context.Background(), pluginapi.SchedulerPickRequest{})
	if handled || errAdvise != nil || resp.Handled || resp.AuthID != "" {
		t.Fatalf("AdviseSessionBinding on nil host = (%#v, %v, %v), want zero values", resp, handled, errAdvise)
	}
	resp, handled, report, errAdvise := nilHost.AdviseSessionBindingWithOutcome(context.Background(), pluginapi.SchedulerPickRequest{})
	if handled || report != nil || errAdvise != nil || resp.Handled || resp.AuthID != "" {
		t.Fatalf("AdviseSessionBindingWithOutcome on nil host = (%#v, %v, %v, %v), want zero values", resp, handled, report != nil, errAdvise)
	}

	emptyHost := &Host{}
	if emptyHost.HasSessionBindingAdvisor() {
		t.Fatal("HasSessionBindingAdvisor on empty host = true, want false")
	}
	resp, handled, errAdvise = emptyHost.AdviseSessionBinding(context.Background(), pluginapi.SchedulerPickRequest{})
	if handled || errAdvise != nil || resp.Handled || resp.AuthID != "" {
		t.Fatalf("AdviseSessionBinding on empty host = (%#v, %v, %v), want zero values", resp, handled, errAdvise)
	}
	resp, handled, report, errAdvise = emptyHost.AdviseSessionBindingWithOutcome(context.Background(), pluginapi.SchedulerPickRequest{})
	if handled || report != nil || errAdvise != nil || resp.Handled || resp.AuthID != "" {
		t.Fatalf("AdviseSessionBindingWithOutcome on empty host = (%#v, %v, %v, %v), want zero values", resp, handled, report != nil, errAdvise)
	}
}
