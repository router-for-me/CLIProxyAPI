// Command compare calls both exported tables of one example in an isolated process.
package main

/*
#cgo linux LDFLAGS: -ldl
#include "../legacy/v1.h"
#include <dlfcn.h>
static cliproxy_plugin_api api;
static void release(void *p, size_t n) { free(p); }
static int stub(void *ctx, const char *method, const uint8_t *in, size_t n, cliproxy_buffer *out) {
    const char *s = "{\"ok\":true,\"result\":{}}";
    if (!strcmp(method, "host.model.execute_stream")) s = "{\"ok\":true,\"result\":{\"status_code\":200,\"stream_id\":\"local\"}}";
    if (!strcmp(method, "host.model.stream_read")) s = "{\"ok\":true,\"result\":{\"done\":true}}";
    out->ptr = strdup(s);
    out->len = strlen(s);
    return 0;
}
static void *load(const char *path) {
    void *lib = dlopen(path, RTLD_NOW|RTLD_LOCAL);
    if (!lib) return NULL;
    int (*init)(const cliproxy_host_api*, cliproxy_plugin_api*) = dlsym(lib,"cliproxy_plugin_init");
    static cliproxy_host_api host = {1, NULL, stub, release};
    if (!init || init(&host, &api) || !api.call || !api.free_buffer) return NULL;
    return dlsym(lib, "cliproxy_plugin_init_v2");
}
static int legacy(const char *method, const uint8_t *input, size_t n, cliproxy_buffer *out) {
    return api.call(method, input, n, out);
}
static void drop(cliproxy_buffer b) { api.free_buffer(b.ptr,b.len); }
static void stop(void) { if (api.shutdown) api.shutdown(); }
*/
import "C"
import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"unsafe"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2/native"
)

type record = map[string]any

func must(err error) {
	if err != nil {
		panic(err)
	}
}
func legacy(method string, in record) (any, string) {
	raw, err := json.Marshal(in)
	must(err)
	name := C.CString(method)
	defer C.free(unsafe.Pointer(name))
	var out C.cliproxy_buffer
	if C.legacy(name, (*C.uint8_t)(unsafe.Pointer(&raw[0])), C.size_t(len(raw)), &out) != 0 || out.ptr == nil {
		panic(method)
	}
	defer C.drop(out)
	var env struct {
		OK     bool             `json:"ok"`
		Result any              `json:"result"`
		Error  *pluginabi.Error `json:"error"`
	}
	must(json.Unmarshal(C.GoBytes(out.ptr, C.int(out.len)), &env))
	if !env.OK {
		return nil, env.Error.Code
	}
	return env.Result, ""
}
func binary(c *native.Client, method string, in record) (any, string) {
	k, _ := wire.Lookup(wire.Plugin, method)
	f, err := wire.Encode(k, wire.Request, in)
	must(err)
	var out record
	err = c.Call(f, func(r *wire.Frame) error {
		msg, e := r.Message()
		if e != nil {
			return e
		}
		if e = wire.DecodeFields(r, msg, &out, false); e != nil {
			return e
		}
		if msg.GetReuseBody() {
			if in["Body"] == nil {
				return errors.New("missing source body")
			}
			if out == nil {
				out = record{}
			}
			out["Body"] = in["Body"]
		}
		return nil
	})
	var detail *pluginabi.Error
	if errors.As(err, &detail) {
		return nil, detail.Code
	}
	must(err)
	raw, e := json.Marshal(out)
	must(e)
	var normalized any
	must(json.Unmarshal(raw, &normalized))
	return normalized, ""
}
func main() {
	path := C.CString(os.Args[1])
	defer C.free(unsafe.Pointer(path))
	symbol := C.load(path)
	if symbol == nil {
		panic("missing dual entry")
	}
	defer C.stop()
	var calls []string
	c, err := native.Open(symbol, func(in *wire.Frame) (*wire.Frame, error) {
		calls = append(calls, in.Key.Name())
		out := record{}
		switch in.Key.Name() {
		case "host.model.execute_stream":
			out = record{"status_code": 200, "stream_id": "local"}
		case "host.model.stream_read":
			out = record{"done": true}
		}
		return wire.Encode(in.Key, wire.Success, out)
	})
	must(err)
	defer c.Close()
	group, lang, _ := strings.Cut(os.Args[2], "/")
	check := func(method string, in record) record {
		calls = nil
		old, code := legacy(method, in)
		got, actual := binary(c, method, in)
		if code != actual || !reflect.DeepEqual(old, got) {
			panic(fmt.Sprintf("%s %s: business result differs (error codes %q / %q)", os.Args[2], method, code, actual))
		}
		if code != "" {
			if method != "request.translate" || code != "invalid_request" {
				panic(code)
			}
			return nil
		}
		r, _ := got.(record)
		return r
	}
	cfg := map[string]string{"scheduler": "auth_id: chosen", "request-lifecycle": "reject_keyword: stop", "codex-service-tier": "fast: true"}
	reg := record{"schema_version": 16, "config_yaml": []byte(cfg[group])}
	for _, method := range []string{"plugin.register", "plugin.reconfigure"} {
		if check(method, reg)["capabilities"] == nil {
			panic("missing capabilities")
		}
	}
	body := []byte("{\"model\":\"local\"}")
	req := record{"Body": body}
	switch group {
	case "simple":
		check("auth.parse", record{"RawJSON": body})
		check("auth.refresh", record{"StorageJSON": body})
		check("request.translate", req)
		if lang != "go" && check("request.translate", record{}) != nil {
			panic("missing body accepted")
		}
	case "scheduler":
		if check("scheduler.pick", record{"Candidates": []any{record{"ID": "chosen"}}})["AuthID"] != "chosen" {
			panic("wrong selection")
		}
	case "request-lifecycle":
		if check("request.intercept_before", record{"RequestID": "one", "Body": []byte("stop")})["Terminate"] != true {
			panic("not terminated")
		}
	case "frontend-auth-exclusive":
		if check("frontend_auth.authenticate", record{})["Authenticated"] == true {
			panic("not denied")
		}
		if check("frontend_auth.authenticate", record{"Headers": record{"X-Example-Frontend-Auth": []string{"exclusive"}}})["Authenticated"] != true {
			panic("not allowed")
		}
	case "codex-service-tier":
		r := check("request.normalize", record{"ToFormat": "codex", "Model": "gpt-5.5", "Body": body})
		var decoded struct{ Body []byte }
		raw, e := json.Marshal(r)
		must(e)
		must(json.Unmarshal(raw, &decoded))
		if !strings.Contains(string(decoded.Body), "priority") {
			panic("tier not set")
		}
	case "host-model-callback":
		for _, implicit := range []string{"false", "true"} {
			check("management.handle", record{"Query": map[string][]string{"stream": {"true"}, "implicit_close": {implicit}}})
			want := "host.model.execute_stream,host.model.stream_read"
			if implicit == "false" {
				want += ",host.model.stream_close"
			}
			if strings.Join(calls, ",") != want {
				panic(fmt.Sprint(calls))
			}
		}
	case "host-callback-auth-files":
		check("management.handle", record{})
		if strings.Join(calls, ",") != "host.auth.list" {
			panic("missing auth callback")
		}
	case "claude-web-search-router":
		check("model.route", record{"Model": "local", "Body": body})
		check("executor.identifier", record{})
	default:
		methods := map[string]string{"model": "model.static", "auth": "auth.parse", "frontend-auth": "frontend_auth.authenticate", "executor": "executor.execute executor.execute_stream", "protocol-format": "executor.execute", "request-translator": "request.translate", "request-normalizer": "request.normalize", "response-translator": "response.translate", "response-normalizer": "response.normalize_before response.normalize_after", "thinking": "thinking.apply", "usage": "usage.handle", "cli": "command_line.execute", "management-api": "management.handle", "host-callback": "management.handle"}
		if methods[group] == "" {
			panic(group)
		}
		for _, method := range strings.Fields(methods[group]) {
			check(method, req)
		}
		if group == "host-callback" && len(calls) < 2 {
			panic("missing HTTP or log callback")
		}
	}
}
