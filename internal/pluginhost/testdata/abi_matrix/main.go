// Command abi_matrix exercises the public SDK without opening a network listener.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginhost"
)

func main() {
	h := pluginhost.New()
	defer h.ShutdownAll()
	enabled := true
	items := map[string]pluginhost.PluginInstanceConfig{}
	for i := range 2 {
		items[fmt.Sprintf("fixture-%d", i)] = pluginhost.PluginInstanceConfig{Enabled: &enabled}
	}
	h.ApplyConfig(context.Background(), pluginhost.RuntimeConfig{Dir: os.Args[1], Enabled: true, Configs: items})
	for _, p := range h.RegisteredPlugins() {
		if !p.Fused {
			fmt.Println("REGISTERED", p.Metadata.Name)
		}
	}
}
