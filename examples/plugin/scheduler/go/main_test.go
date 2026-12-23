package main

import (
	"github.com/router-for-me/CLIProxyAPI/v8/examples/plugin/internal/bridge"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"testing"
)

func TestV2Scheduler(t *testing.T) {
	for _, deny := range []bool{false, true} {
		currentConfig.Store(pluginConfig{Deny: deny, Delegate: pluginapi.SchedulerBuiltinRoundRobin})
		out, err := pickAuth(bridge.Request{Raw: []byte("{}")})
		if deny {
			if err == nil {
				t.Fatal("denied pick accepted")
			}
		} else if err != nil || !out.(pluginapi.SchedulerPickResponse).Handled {
			t.Fatal(out, err)
		}
	}
}
