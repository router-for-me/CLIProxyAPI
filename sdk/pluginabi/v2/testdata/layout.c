#include "../cliproxy_v2.h"
#include <stddef.h>
_Static_assert(sizeof(((cpa_view_v2*)0)->len) == 8, "length must be 64-bit");
_Static_assert(offsetof(cpa_plugin_v2, instance) == 16, "instance offset");
_Static_assert(offsetof(cpa_host_v2, call) == offsetof(cpa_plugin_v2, call), "common prefix");
_Static_assert(offsetof(cpa_frame_v2, metadata) == 16, "metadata alignment");
static int32_t CPA_CALL invoke(uint64_t id, uint32_t method, const cpa_frame_v2 *frame, cpa_reply_v2 reply, uint64_t ticket) {
    return reply(ticket, frame);
}
cpa_call_v2 check_call = invoke;
