#include "../c/binding.h"
#include <assert.h>
#include <string.h>
int main(void) {
    const uint8_t data[] = {0x10, 0x01};
    Cpa__Message *msg = cpa__message__unpack(NULL, sizeof(data), data);
    assert(msg && msg->has_reuse_body && msg->reuse_body);
    uint8_t out[2];
    assert(cpa__message__pack(msg, out) == 2 && !memcmp(out, data, 2));
    cpa__message__free_unpacked(msg, NULL);
    cpa_view_v2 view = {data, 2}, result;
    cpa_frame_v2 frame = {sizeof(frame), 1, 0, 1, {NULL, 0}, &view};
    Cpa__SegmentRef ref = CPA__SEGMENT_REF__INIT;
    ref.offset = 1; ref.length = 1;
    assert(cpa_segment(&frame, &ref, &result) == 0 && result.ptr[0] == 1);
    ref.length = UINT64_MAX;
    assert(cpa_segment(&frame, &ref, &result) != 0);
    return 0;
}
