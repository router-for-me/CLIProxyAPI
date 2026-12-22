// Shared transport for the generated, constant-response examples.
#include "../../../sdk/pluginabi/v2/cliproxy_v2.h"
#include <stdlib.h>

static int32_t CPA_CALL invoke_v2(uint64_t, uint32_t, const cpa_frame_v2 *, cpa_reply_v2, uint64_t);
static void CPA_CALL stop_v2(uint64_t id) { free((void *)(uintptr_t)id); }
CPA_EXPORT int32_t CPA_CALL cliproxy_plugin_init_v2(const cpa_host_v2 *host, cpa_plugin_v2 *api) {
    if (!host || !api || host->size < sizeof(*host) || api->size < sizeof(*api) ||
        host->version != 2 || host->features & CPA_V2_REQUIRED_MASK || !host->call) return 1;
    cpa_host_v2 *client = malloc(sizeof(*client));
    if (!client) return 1;
    *client = *host;
    *api = (cpa_plugin_v2){2, sizeof(*api), 0, (uintptr_t)client, invoke_v2, stop_v2};
    return 0;
}
static int32_t CPA_CALL discard_v2(uint64_t ticket, const cpa_frame_v2 *output) {
    (void)ticket;
    return output && output->kind == CPA_V2_RESULT ? 0 : 1;
}
static inline void callback_v2(uint64_t id, uint32_t method, cpa_view_v2 meta) {
    const cpa_host_v2 *host = (const cpa_host_v2 *)(uintptr_t)id;
    cpa_frame_v2 request = {sizeof(request), CPA_V2_REQUEST, 0, 0, meta, NULL};
    host->call(host->instance, method, &request, discard_v2, 1);
}
