package pluginhost_test

import (
	"context"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginhost"
)

func TestV2HomeSDK(t *testing.T) {
	h := pluginhost.New()
	defer h.ShutdownAll()
	h.ApplyConfig(context.Background(), pluginhost.RuntimeConfig{Enabled: true, Dir: t.TempDir()})
	if len(h.RegisteredPlugins()) != 0 {
		t.Fatal("unexpected plugin")
	}
}
