//go:build ignore

// Exercise representative plugin methods with local, non-network callbacks.
#include "../../../../sdk/pluginabi/v2/cliproxy_v2.h"
#include <dlfcn.h>
#include <stdio.h>
#include <string.h>
static uint32_t replies, logs, http_calls;
static int32_t CPA_CALL accept(uint64_t id, const cpa_frame_v2 *f) {
    if (!f || f->kind != (id == 54 ? CPA_V2_FAILURE : CPA_V2_RESULT)) return 1;
    if (id >= 24 && id <= 27 && (!f->count || !f->segments[0].len)) return 1;
    replies++;
    return 0;
}
static int32_t CPA_CALL callback(uint64_t id, uint32_t method, const cpa_frame_v2 *f, cpa_reply_v2 reply, uint64_t ticket) {
    if (method == 13) logs++;
    if (method == 1) http_calls++;
    cpa_frame_v2 result = {sizeof(result), CPA_V2_RESULT};
    return reply(ticket, &result);
}
static int check(cpa_plugin_v2 *p, uint32_t method) {
    cpa_frame_v2 in = {sizeof(in), CPA_V2_REQUEST};
    // Registration must advertise the same semantic version as the current host.
    static const uint8_t schema[] = {10,22,10,20,10,14,'s','c','h','e','m','a','_','v','e','r','s','i','o','n',18,2,32,16};
    if (method == 1) in.metadata = (cpa_view_v2){schema, sizeof(schema)};
    replies = 0;
    return p->call(p->instance, method, &in, accept, method) || replies != 1;
}
int main(int argc, char **argv) {
    if (argc != 3) return 1;
    void *lib = dlopen(argv[1], RTLD_NOW | RTLD_LOCAL);
    if (!lib) return 2;
    cpa_init_v2 init = (cpa_init_v2)dlsym(lib, "cliproxy_plugin_init_v2");
    cpa_host_v2 host = {2, sizeof(host), 0, 1, callback};
    cpa_plugin_v2 p = {0, sizeof(p)};
    if (!init || init(&host, &p) || p.version != 2 || !p.call || !p.shutdown || check(&p, 1)) return 3;
    if (!strcmp(argv[2], "executor")) {
        for (uint32_t m = 24; m <= 27; m++) if (check(&p, m)) return m;
        if (check(&p, 54)) return 4;
    }
    if (!strcmp(argv[2], "host-callback") && (check(&p, 50) || !logs || !http_calls)) return 5;
    p.shutdown(p.instance);
    return 0;
}
