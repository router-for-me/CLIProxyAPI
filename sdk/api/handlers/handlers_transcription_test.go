package handlers

import (
	"context"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/transcription"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAudioTranscriptionDirectPluginRoute(t *testing.T) {
	host := &mockPluginUsageHost{}
	host.hasRouters = true
	host.route = func(context.Context, pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
		return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: "audio-plugin"}, true
	}
	handler := NewBaseAPIHandlers(&config.SDKConfig{}, nil)
	handler.SetModelRouterHost(host)
	payload := []byte(`{"model":"asr","file":{"filename":"a.mp3","data":"QUJD"}}`)
	var mode transcription.Mode
	ctx := transcription.WithModeCallback(t.Context(), func(m transcription.Mode) { mode = m })
	_, _, errMsg := handler.ExecuteWithAuthManager(ctx, transcription.Format, "asr", payload, "")
	if errMsg != nil {
		t.Fatalf("plugin request: %v", errMsg)
	}
	if mode != transcription.ModeChat {
		t.Fatalf("reported mode = %q, want %q", mode, transcription.ModeChat)
	}
	if host.lastOptions.SourceFormat != translator.FormatOpenAI || host.lastOptions.ResponseFormat != translator.FormatOpenAI ||
		ojson.GetBytesNoCopy(host.lastRequest.Payload, "messages.0.content.1.input_audio.data").String() != "QUJD" {
		t.Fatalf("expected an OpenAI chat request, got %s", host.lastRequest.Payload)
	}
}
