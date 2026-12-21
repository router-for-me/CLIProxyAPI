#ifndef CPA_V2_BINDING_H
#define CPA_V2_BINDING_H
#include "../cliproxy_v2.h"
#include "contract.pb-c.h"
int cpa_segment(const cpa_frame_v2 *, const Cpa__SegmentRef *, cpa_view_v2 *);
int32_t cpa_send(cpa_reply_v2, uint64_t, uint32_t, cpa_view_v2, const cpa_view_v2 *, uint32_t);
#endif
