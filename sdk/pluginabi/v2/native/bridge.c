//go:build cgo && !windows

#include "bridge.h"
extern int32_t cpaGoV2Call(uint64_t, uint32_t, void*, void*, uint64_t);
extern int32_t cpaGoV2Reply(uint64_t, void*);
extern void cpaGoV2Stop(uint64_t);
static int32_t CPA_CALL dispatch(uint64_t id, uint32_t method, const cpa_frame_v2* f, cpa_reply_v2 reply, uint64_t t) {
    return cpaGoV2Call(id, method, (void*)f, (void*)reply, t);
}
static _Thread_local uint64_t active_ticket;
static int32_t CPA_CALL deliver(uint64_t t, const cpa_frame_v2* f) {
    if (!t || active_ticket != t) return 1;
    return cpaGoV2Reply(t, (void*)f);
}
static void CPA_CALL stop(uint64_t id) { cpaGoV2Stop(id); }
void *cpa_call_address(void) { return (void*)dispatch; }
void *cpa_shutdown_address(void) { return (void*)stop; }
void *cpa_alloc(size_t size) { return calloc(1, size); }
int32_t cpa_init_call(void *fn, void *h, void *p) { return ((cpa_init_v2)fn)(h,p); }
int cpa_on_stack(void) { return active_ticket != 0; }
int32_t cpa_invoke(void *fn, uint64_t id, uint32_t method, void *f, uint64_t t) {
    uint64_t previous = active_ticket;
    active_ticket = t;
    int32_t rc = ((cpa_call_v2)fn)(id, method, f, deliver, t);
    active_ticket = previous;
    return rc;
}
int32_t cpa_respond(void *fn, uint64_t t, void *f) { return ((cpa_reply_v2)fn)(t, f); }
void cpa_stop(void *fn, uint64_t id) { ((cpa_shutdown_v2)fn)(id); }
