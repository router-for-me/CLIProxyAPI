package wire

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2/pb"
)

func TestV2Contract(t *testing.T) {
	if len(pb.PluginMethod_name) != 55 || len(pb.HostMethod_name) != 24 || pb.PluginMethod_name[4] != "P_PLUGIN_SHUTDOWN" || pb.HostMethod_name[11] != "H_STREAM_EMIT" || pb.HostMethod_name[23] != "H_MODEL_CATALOG" {
		t.Fatal("ABI method table mismatch")
	}
}
