#include "v1.h"
#include <dlfcn.h>
#include <stdio.h>
int main(int argc, char **argv) {
    if (argc != 2) return 1;
    void *lib = dlopen(argv[1], RTLD_NOW | RTLD_LOCAL);
    if (!lib) { fprintf(stderr, "%s\n", dlerror()); return 2; }
    int (*init)(const cliproxy_host_api*, cliproxy_plugin_api*) = dlsym(lib, "cliproxy_plugin_init");
    if (!init) return 3;
    cliproxy_host_api host = {1, NULL, NULL, NULL};
    cliproxy_plugin_api api = {0};
    if (init(&host, &api) || api.abi_version != 1 || !api.call || !api.free_buffer) return 4;
    cliproxy_buffer out = {0};
    const char req[] = "{\"schema_version\":16}";
    if (api.call("plugin.register", (const uint8_t*)req, strlen(req), &out) || !out.ptr || !out.len) return 5;
    fwrite(out.ptr, 1, out.len, stdout);
    api.free_buffer(out.ptr, out.len);
    if (api.shutdown) api.shutdown();
    return 0;
}
