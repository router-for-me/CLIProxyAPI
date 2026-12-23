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
	"github.com/router-for-me/CLIProxyAPI/v8/examples/plugin/internal/bridge"
	"strings"
	"sync/atomic"
	"unsafe"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"go.yaml.in/yaml/v4"
)

var fastEnabled atomic.Bool

type envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *envelopeError  `json:"error,omitempty"`
}

type envelopeError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type lifecycleRequest struct {
	ConfigYAML []byte `json:"config_yaml"`
}

type pluginConfig struct {
	Fast bool `yaml:"fast"`
}

type registration struct {
	SchemaVersion uint32                 `json:"schema_version"`
	Metadata      pluginapi.Metadata     `json:"metadata"`
	Capabilities  registrationCapability `json:"capabilities"`
}

type registrationCapability struct {
	RequestNormalizer bool `json:"request_normalizer"`
}

func main() {}

func initLegacy(_ *C.cliproxy_host_api, plugin *C.cliproxy_plugin_api) C.int {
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
func cliproxyPluginShutdown() {}

func handleMethod(method string, request []byte) ([]byte, error) {
	v, err := dispatch(method, bridge.Request{Raw: request})
	if e, ok := err.(*pluginabi.Error); ok {
		return errorEnvelope(e.Code, e.Message), nil
	}
	if err != nil {
		return nil, err
	}
	return okEnvelope(v)
}

func dispatch(method string, request bridge.Request) (any, error) {
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		if errConfigure := configure(request); errConfigure != nil {
			return nil, errConfigure
		}
		return pluginRegistration(), nil
	case pluginabi.MethodRequestNormalize:
		return normalizeRequest(request)
	default:
		return nil, pluginabi.NewError("unknown_method", "unknown method: "+method)
	}
}

func configure(raw bridge.Request) error {
	var req lifecycleRequest
	if raw.Present() {
		if errUnmarshal := raw.Decode(&req); errUnmarshal != nil {
			return errUnmarshal
		}
	}

	cfg := pluginConfig{}
	if len(req.ConfigYAML) > 0 {
		fast, errDecodeFast := decodeFastConfig(req.ConfigYAML)
		if errDecodeFast != nil {
			return errDecodeFast
		}
		cfg.Fast = fast
	}
	fastEnabled.Store(cfg.Fast)
	return nil
}

func pluginRegistration() registration {
	return registration{
		SchemaVersion: pluginabi.SchemaVersion,
		Metadata: pluginapi.Metadata{
			Name:             "codex-service-tier",
			Version:          "0.1.0",
			Author:           "router-for-me",
			GitHubRepository: "https://github.com/router-for-me/CLIProxyAPI",
			Logo:             "https://raw.githubusercontent.com/router-for-me/CLIProxyAPI/main/docs/logo.png",
			ConfigFields: []pluginapi.ConfigField{{
				Name:        "fast",
				Type:        pluginapi.ConfigFieldTypeBoolean,
				Description: "Sets Codex gpt-5.5 Responses requests to the priority service tier.",
			}},
		},
		Capabilities: registrationCapability{
			RequestNormalizer: true,
		},
	}
}

func normalizeRequest(raw bridge.Request) (any, error) {
	var req pluginapi.RequestTransformRequest
	if errUnmarshal := raw.Decode(&req); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	body := req.Body
	if !shouldSetPriorityServiceTier(req) {
		return pluginapi.PayloadResponse{Body: body}, nil
	}
	updated, okSet := setPriorityServiceTier(body)
	if !okSet {
		return pluginapi.PayloadResponse{Body: body}, nil
	}
	return pluginapi.PayloadResponse{Body: updated}, nil
}

func shouldSetPriorityServiceTier(req pluginapi.RequestTransformRequest) bool {
	if !fastEnabled.Load() {
		return false
	}
	if !strings.EqualFold(req.ToFormat, "codex") {
		return false
	}
	return req.Model == "gpt-5.5"
}

func decodeFastConfig(configYAML []byte) (bool, error) {
	var cfg pluginConfig
	if errUnmarshal := yaml.Unmarshal(configYAML, &cfg); errUnmarshal != nil {
		return false, errUnmarshal
	}
	return cfg.Fast, nil
}

func setPriorityServiceTier(body []byte) ([]byte, bool) {
	doc := ojson.NewDoc(body)
	errSet := doc.Set("service_tier", "priority")
	if errSet != nil {
		return nil, false
	}
	return doc.Bytes(), true
}

func okEnvelope(v any) ([]byte, error) {
	raw, errMarshal := json.Marshal(v)
	if errMarshal != nil {
		return nil, errMarshal
	}
	return json.Marshal(envelope{OK: true, Result: raw})
}

func errorEnvelope(code, message string) []byte {
	raw, _ := json.Marshal(envelope{OK: false, Error: &envelopeError{Code: code, Message: message}})
	return raw
}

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

func legacyInit(host, plugin unsafe.Pointer) int {
	return int(initLegacy((*C.cliproxy_host_api)(host), (*C.cliproxy_plugin_api)(plugin)))
}
