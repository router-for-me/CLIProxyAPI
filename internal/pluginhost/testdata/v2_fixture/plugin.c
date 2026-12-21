#include <stdlib.h>
#include <string.h>
#include <stdio.h>
#include <stdint.h>

// Benchmarks issue one synchronous call at a time per isolated fixture.
static uint64_t stats[4];
void cpa_fixture_take(uint64_t *out) {
    memcpy(out, stats, sizeof(stats));
    memset(stats, 0, sizeof(stats));
}
static void *allocate(size_t n) {
    stats[0]++;
    stats[1] += n;
    return malloc(n);
}
#ifdef INIT_COUNT
static void count_init(char version) {
    FILE *f = fopen(getenv("CPA_INIT_COUNT"), "a");
    if (f) { fputc(version, f); fclose(f); }
}
#endif
#ifndef ONLY_BINARY
#include "../abi_matrix/legacy/v1.h"
static cliproxy_host_api legacy_host;
static const uint8_t *lookup(const uint8_t *buf, size_t len, const char *key, size_t *size) {
    size_t n = strlen(key);
    for (size_t i = 0; i + n <= len; i++) {
        if (!memcmp(buf + i, key, n)) {
            const uint8_t *start = buf + i + n;
            const uint8_t *end = memchr(start, '"', len - i - n);
            if (!end) return NULL;
            *size = end - start;
            return start;
        }
    }
    return NULL;
}
static int forward_legacy(void) {
    const char query[] = "{\"stream_id\":\"1\"}";
    cliproxy_buffer read = {0}, pushed = {0};
    if (legacy_host.call(legacy_host.host_ctx, "host.model.stream_read", (const uint8_t*)query, sizeof(query)-1, &read)) return 1;
    size_t n = 0;
    const uint8_t *b = lookup(read.ptr, read.len, "\"payload\":\"", &n);
    int rc = 1;
    if (b && n < 1500) {
        char data[1600];
        int count = snprintf(data, sizeof(data), "{\"stream_id\":\"1\",\"payload\":\"%.*s\"}", (int)n, b);
        stats[2] += count;
        rc = legacy_host.call(legacy_host.host_ctx, "host.stream.emit", (const uint8_t*)data, count, &pushed);
        if (pushed.ptr) legacy_host.free_buffer(pushed.ptr,pushed.len);
    }
    if (read.ptr) legacy_host.free_buffer(read.ptr,read.len);
    return rc;
}
static int call(const char *method, const uint8_t *input, size_t len, cliproxy_buffer *result) {
    if (!strcmp(method, "usage.handle") && forward_legacy()) return 1;
    if (!strcmp(method, "request.translate") || !strcmp(method, "request.normalize") || !strcmp(method, "response.translate")) {
        size_t n = 0;
        const uint8_t *b = lookup(input, len, "\"Body\":\"", &n);
        if (!b) return 1;
        const char prefix[] = "{\"ok\":true,\"result\":{\"Body\":\"";
        result->len = sizeof(prefix)-1 + n + 3;
        char *out = allocate(result->len);
        if (!out) return 1;
        stats[2] += result->len;
        memcpy(out, prefix, sizeof(prefix)-1);
        memcpy(out + sizeof(prefix)-1, b, n);
        if (method[8] == 'n' && n) out[sizeof(prefix)-1] = 'Q';
        memcpy(out + sizeof(prefix)-1 + n, "\"}}", 3);
        result->ptr = out;
        return 0;
    }
    const char *response = strcmp(method, "plugin.register") ? "{\"ok\":true,\"result\":{}}" :
        "{\"ok\":true,\"result\":{\"schema_version\":16,\"metadata\":{\"Name\":\"legacy\",\"Author\":\"matrix\",\"Version\":\"1.0.0\",\"GitHubRepository\":\"https://example.invalid/test\"},\"capabilities\":{\"request_translator\":true}}}";
    result->len = strlen(response);
    result->ptr = allocate(result->len);
    if (!result->ptr) return 1;
    stats[2] += result->len;
    memcpy(result->ptr, response, result->len);
    return 0;
}
static void release(void *ptr, size_t len) { free(ptr); }
static void shutdown_plugin(void) {}
CLIPROXY_EXPORT int cliproxy_plugin_init(const cliproxy_host_api *host, cliproxy_plugin_api *api) {
#ifdef INIT_COUNT
    count_init('1');
#endif
    legacy_host = *host;
    *api = (cliproxy_plugin_api){1, call, release, shutdown_plugin};
    return 0;
}
#endif
#ifndef ONLY_LEGACY
#include "../../../../sdk/pluginabi/v2/cliproxy_v2.h"
// Fixed registration vector; independent of the host encoder and its dependencies.
static const uint8_t registration[] = {10,194,1,10,20,10,14,115,99,104,101,109,97,95,118,101,114,115,105,111,110,18,2,32,16,10,124,10,8,109,101,116,97,100,97,116,97,18,112,66,110,10,16,10,4,78,97,109,101,18,8,50,6,98,105,110,97,114,121,10,18,10,7,86,101,114,115,105,111,110,18,7,50,5,49,46,48,46,48,10,18,10,6,65,117,116,104,111,114,18,8,50,6,109,97,116,114,105,120,10,50,10,16,71,105,116,72,117,98,82,101,112,111,115,105,116,111,114,121,18,30,50,28,104,116,116,112,115,58,47,47,101,120,97,109,112,108,101,46,105,110,118,97,108,105,100,47,116,101,115,116,10,44,10,12,99,97,112,97,98,105,108,105,116,105,101,115,18,28,66,26,10,24,10,18,114,101,113,117,101,115,116,95,116,114,97,110,115,108,97,116,111,114,18,2,16,1};
static const uint8_t reuse[] = {16, 1};
static cpa_host_v2 binary_host;
static int32_t CPA_CALL ignore(uint64_t id, const cpa_frame_v2 *f) { return f->kind != CPA_V2_RESULT; }
static int32_t CPA_CALL forward(uint64_t id, const cpa_frame_v2 *f) {
    if (!f || f->kind != CPA_V2_RESULT || f->count != 1 || f->segments[0].len != 1024) return 1;
    static const uint8_t meta[] = {10,40,10,16,10,9,115,116,114,101,97,109,95,105,100,18,3,50,1,49,10,20,10,7,112,97,121,108,111,97,100,18,9,58,7,8,0,16,0,24,128,8};
    cpa_frame_v2 in = {sizeof(in), CPA_V2_REQUEST, 0, 1, {meta, sizeof(meta)}, f->segments};
    return binary_host.call(binary_host.instance, 11, &in, ignore, 2);
}
#ifdef FOREIGN_REPLY
#include <pthread.h>
struct attempt { cpa_reply_v2 reply; uint64_t ticket; int32_t rc; };
static void *foreign_reply(void *arg) {
    struct attempt *a = arg;
    cpa_frame_v2 frame = {sizeof(frame), CPA_V2_RESULT};
    a->rc = a->reply(a->ticket, &frame);
    return NULL;
}
#endif
static int32_t CPA_CALL invoke(uint64_t id, uint32_t method, const cpa_frame_v2 *input, cpa_reply_v2 reply, uint64_t ticket) {
    cpa_frame_v2 out = {sizeof(out), CPA_V2_RESULT};
#ifdef FOREIGN_REPLY
    struct attempt a = {reply, ticket, 0};
    pthread_t tid;
    if (pthread_create(&tid, NULL, foreign_reply, &a) || pthread_join(tid, NULL) || !a.rc) return 2;
#endif
    if (method == 1 || method == 3) {
#ifdef REJECT_REGISTRATION
        return 1;
#endif
        out.metadata = (cpa_view_v2){registration, sizeof(registration)};
     } else if (method == 46) {
        static const uint8_t meta[] = {10,18,10,16,10,9,115,116,114,101,97,109,95,105,100,18,3,50,1,49};
        cpa_frame_v2 in = {sizeof(in), CPA_V2_REQUEST, 0, 0, {meta, sizeof(meta)}, NULL};
        return binary_host.call(binary_host.instance, 9, &in, forward, 1);
    } else if (method == 29) {
        if (input->count != 1 || !input->segments[0].len) return 1;
        cpa_view_v2 data = input->segments[0];
        uint8_t *owned = allocate(data.len);
        if (!owned) return 1;
        stats[3] += data.len;
        memcpy(owned, data.ptr, data.len);
        owned[0] = 64;
        out.metadata = input->metadata;
        out.count = 1;
        out.segments = &(cpa_view_v2){owned, data.len};
        int32_t rc = reply(ticket, &out);
        free(owned);
        return rc;
    } else if (method == 24) {
        return reply(ticket, &out);
    } else if (method == 28 || method == 35) {
        out.metadata = (cpa_view_v2){reuse, sizeof(reuse)};
    } else if (method == 2) return 0;
    else return 1;
    return reply(ticket, &out);
}
static void CPA_CALL stop(uint64_t id) {}
CPA_EXPORT int32_t CPA_CALL cliproxy_plugin_init_v2(const cpa_host_v2 *host, cpa_plugin_v2 *api) {
#ifdef INIT_COUNT
    count_init('2');
#endif
    binary_host = *host;
    *api = (cpa_plugin_v2){2, sizeof(*api), 0, 1, invoke, stop};
#ifdef NO_CALL
    api->call = NULL;
#endif
#ifdef SHORT_TABLE
    api->size = 8;
#endif
#ifdef BAD_INIT
    return 1;
#endif
    return 0;
}
#endif
