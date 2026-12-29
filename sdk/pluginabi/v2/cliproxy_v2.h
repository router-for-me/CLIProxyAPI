#ifndef CLIPROXY_V2_H
#define CLIPROXY_V2_H
#include <stddef.h>
#include <stdint.h>
#if defined(_WIN32)
#define CPA_CALL __stdcall
#define CPA_EXPORT __declspec(dllexport)
#else
#define CPA_CALL
#define CPA_EXPORT __attribute__((visibility("default")))
#endif
#ifdef __cplusplus
extern "C" {
#endif
#define CPA_ABI_V2 2u
#define CPA_V2_REQUEST 1u
#define CPA_V2_RESULT 2u
#define CPA_V2_FAILURE 3u
#define CPA_V2_REQUIRED_MASK UINT64_C(0xffffffff00000000)

// Addresses are valid only for the synchronous duration of call or reply.
typedef struct {
    const uint8_t *ptr;
    uint64_t len;
} cpa_view_v2;

typedef struct {
    uint32_t size, kind, flags, count;
    cpa_view_v2 metadata;
    const cpa_view_v2 *segments;
} cpa_frame_v2;

typedef int32_t (CPA_CALL *cpa_reply_v2)(uint64_t ticket, const cpa_frame_v2 *frame);
typedef int32_t (CPA_CALL *cpa_call_v2)(uint64_t instance, uint32_t method,
    const cpa_frame_v2 *frame, cpa_reply_v2 reply, uint64_t ticket);
typedef void (CPA_CALL *cpa_shutdown_v2)(uint64_t instance);

typedef struct {
    uint32_t version, size;
    uint64_t features, instance;
    cpa_call_v2 call;
} cpa_host_v2;

typedef struct {
    uint32_t version, size;
    uint64_t features, instance;
    cpa_call_v2 call;
    cpa_shutdown_v2 shutdown;
} cpa_plugin_v2;

typedef int32_t (CPA_CALL *cpa_init_v2)(const cpa_host_v2 *, cpa_plugin_v2 *);
#ifdef __cplusplus
}
#endif
#endif
