package main

/*
#include <stdint.h>
#include <stdlib.h>

typedef struct {
	void* ptr;
	size_t len;
} cliproxy_buffer;

typedef struct {
	uint32_t abi_version;
	void* host_ctx;
	void* call;
	void* free_buffer;
} cliproxy_host_api;

typedef int (*cliproxy_plugin_call_fn)(char*, uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_plugin_free_fn)(void*, size_t);
typedef void (*cliproxy_plugin_shutdown_fn)(void);

typedef struct {
	uint32_t abi_version;
	cliproxy_plugin_call_fn call;
	cliproxy_plugin_free_fn free_buffer;
	cliproxy_plugin_shutdown_fn shutdown;
} cliproxy_plugin_api;

extern int cliproxyPluginCall(char*, uint8_t*, size_t, cliproxy_buffer*);
extern void cliproxyPluginFree(void*, size_t);
extern void cliproxyPluginShutdown(void);
*/
import "C"

import (
	"fmt"
	"time"
	"unsafe"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

// Schema 11 is sufficient for all three hooks and works with v8.1.14.
const schemaVersion = 11

var guard policy

func main() {}

//export cliproxy_plugin_init
func cliproxy_plugin_init(_ *C.cliproxy_host_api, plugin *C.cliproxy_plugin_api) C.int {
	if plugin == nil {
		return 1
	}
	plugin.abi_version = C.uint32_t(pluginabi.ABIVersion)
	plugin.call = C.cliproxy_plugin_call_fn(C.cliproxyPluginCall)
	plugin.free_buffer = C.cliproxy_plugin_free_fn(C.cliproxyPluginFree)
	plugin.shutdown = C.cliproxy_plugin_shutdown_fn(C.cliproxyPluginShutdown)
	return 0
}

//export cliproxyPluginCall
func cliproxyPluginCall(method *C.char, request *C.uint8_t, requestLen C.size_t, response *C.cliproxy_buffer) C.int {
	if response != nil {
		response.ptr = nil
		response.len = 0
	}
	if method == nil {
		writeResponse(response, errorEnvelope("invalid_method", "method is required"))
		return 1
	}
	var requestBytes []byte
	if request != nil && requestLen > 0 {
		requestBytes = C.GoBytes(unsafe.Pointer(request), C.int(requestLen))
	}
	raw, errHandle := handleMethod(C.GoString(method), requestBytes)
	if errHandle != nil {
		writeResponse(response, errorEnvelope("plugin_error", errHandle.Error()))
		return 1
	}
	writeResponse(response, raw)
	return 0
}

//export cliproxyPluginFree
func cliproxyPluginFree(ptr unsafe.Pointer, len C.size_t) {
	if ptr != nil {
		C.free(ptr)
	}
}

//export cliproxyPluginShutdown
func cliproxyPluginShutdown() { guard.clear() }

func writeResponse(response *C.cliproxy_buffer, raw []byte) {
	if response == nil || len(raw) == 0 {
		return
	}
	ptr := C.CBytes(raw)
	if ptr == nil {
		return
	}
	response.ptr = ptr
	response.len = C.size_t(len(raw))
}

func errorEnvelope(code, message string) []byte {
	raw, _ := pluginabi.NewErrorEnvelope(code, message)
	return raw
}

func handleMethod(method string, raw []byte) ([]byte, error) {
	var result any = struct{}{}
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		var req struct {
			SchemaVersion uint32 `json:"schema_version"`
			ConfigYAML    []byte `json:"config_yaml"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		if req.SchemaVersion < schemaVersion {
			return nil, fmt.Errorf("quota-reserve requires host schema %d or newer", schemaVersion)
		}
		cfg := config{Reserve: 20, Throttle: 40}
		if err := yaml.Unmarshal(req.ConfigYAML, &cfg); err != nil {
			return nil, fmt.Errorf("invalid quota-reserve configuration")
		}
		if err := guard.configure(cfg); err != nil {
			return nil, err
		}
		result = registration()
	case pluginabi.MethodUsageHandle:
		var usage pluginapi.UsageRecord
		if err := json.Unmarshal(raw, &usage); err != nil {
			return nil, err
		}
		guard.observe(usage, time.Now().Unix())
	case pluginabi.MethodRequestInterceptBefore:
		// The host has not selected a credential yet.
	case pluginabi.MethodRequestInterceptAfter:
		var req pluginapi.RequestInterceptRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		index, _ := req.Metadata["selected_auth_index"].(string)
		result = guard.admit(index, req.CallerScope, req.RequestID, time.Now().Unix())
	default:
		return pluginabi.NewErrorEnvelope("unknown_method", "unsupported quota-reserve method")
	}
	data, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return json.Marshal(pluginabi.Envelope{OK: true, Result: data})
}

func registration() map[string]any {
	return map[string]any{
		"schema_version": schemaVersion,
		"metadata": pluginapi.Metadata{
			Name: "quota-reserve", Version: "0.1.0", Author: "yonnock",
			GitHubRepository: "https://github.com/router-for-me/CLIProxyAPI",
			ConfigFields: []pluginapi.ConfigField{
				{Name: "priority_scopes", Type: pluginapi.ConfigFieldTypeArray, Description: "Authenticated caller scopes exempt from this policy."},
				{Name: "reserve_percent", Type: pluginapi.ConfigFieldTypeInteger, Description: "Remaining percentage reserved for priority callers."},
				{Name: "throttle_percent", Type: pluginapi.ConfigFieldTypeInteger, Description: "Remaining percentage at which ordinary callers share one admission per ten seconds per credential."},
			},
		},
		"capabilities": map[string]bool{
			"usage_plugin":                         true,
			"request_interceptor":                  true,
			"request_interceptor_omit_body_before": true,
			"request_interceptor_omit_body_after":  true,
		},
	}
}
