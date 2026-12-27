package main

import "C"
import (
	"github.com/router-for-me/CLIProxyAPI/v8/examples/plugin/internal/bridge"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2/native"
	"unsafe"
)

//export cliproxy_plugin_init_v2
func cliproxy_plugin_init_v2(host, plugin unsafe.Pointer) C.int {
	return C.int(native.Init(host, plugin, bridge.Binary(dispatch), nil))
}
