//go:build !cpa_v2_only

package main

import "C"
import "unsafe"

//export cliproxy_plugin_init
func cliproxy_plugin_init(host, plugin unsafe.Pointer) C.int { return C.int(legacyInit(host, plugin)) }
