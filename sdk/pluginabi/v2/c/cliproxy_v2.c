#include "binding.h"
int cpa_segment(const cpa_frame_v2 *frame, const Cpa__SegmentRef *ref, cpa_view_v2 *out) {
    if (!frame || frame->size < sizeof(*frame) || !frame->segments || !ref || !out ||
        ref->index >= frame->count) return 1;
    cpa_view_v2 src = frame->segments[ref->index];
    if ((src.len && !src.ptr) || src.len > SIZE_MAX || ref->offset > src.len ||
        ref->length > src.len - ref->offset) return 1;
    out->ptr = src.ptr ? src.ptr + ref->offset : NULL;
    out->len = ref->length;
    return 0;
}
int32_t cpa_send(cpa_reply_v2 reply, uint64_t ticket, uint32_t kind, cpa_view_v2 metadata,
                 const cpa_view_v2 *segments, uint32_t count) {
    cpa_frame_v2 frame = {sizeof(frame), kind, 0, count, metadata, segments};
    return reply ? reply(ticket, &frame) : 1;
}
