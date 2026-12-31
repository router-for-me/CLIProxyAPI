package pluginhost

import "fmt"

func chooseEntry(hasV2, hasV1 bool) (uint32, error) {
	if hasV2 {
		return 2, nil
	}
	if hasV1 {
		return 1, nil
	}
	return 0, fmt.Errorf("missing cliproxy_plugin_init or cliproxy_plugin_init_v2")
}
