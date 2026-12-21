#include "business.h"
#include "binding.h"
#include <stdatomic.h>

static Cpa__Value *field(Cpa__Record *r, const char *name) {
    if (r) for (size_t i = 0; i < r->n_fields; i++)
        if (!strcmp(r->fields[i]->name, name)) return r->fields[i]->value;
    return NULL;
}
static const char *text_field(Cpa__Record *r, const char *name, const char *fallback) {
    Cpa__Value *v = field(r, name);
    return v && v->kind_case == CPA__VALUE__KIND_TEXT ? v->text : fallback;
}
static Cpa__Record *object(Cpa__Record *r, const char *name) {
    Cpa__Value *v = field(r, name);
    return v && v->kind_case == CPA__VALUE__KIND_OBJECT ? v->object : NULL;
}
static int32_t dynamic_reply(uint32_t method, const cpa_frame_v2 *in, cpa_reply_v2 reply, uint64_t ticket, cpa_view_v2 tmpl) {
    static atomic_long usage;
    Cpa__Message *input = cpa__message__unpack(NULL, in->metadata.len, in->metadata.ptr);
    Cpa__Message *output = cpa__message__unpack(NULL, tmpl.len, tmpl.ptr);
    int32_t rc = 1;
    char *body = NULL;
    if (!input || !output) goto done;
    Cpa__Record *r = input->fields;
    cpa_view_v2 raw = {(const uint8_t *)"", 0};
    const char *key = method == 9 ? "RawJSON" : method == 12 ? "StorageJSON" : method == 26 ? "Payload" : "Body";
    Cpa__Value *data = field(r, key);
    if (data && data->kind_case != CPA__VALUE__KIND_NULL &&
        (data->kind_case != CPA__VALUE__KIND_SEGMENT || cpa_segment(in, data->segment, &raw))) goto done;
    Cpa__Value *slot = NULL;
    if (output->reuse_body) {
        if (data && data->kind_case == CPA__VALUE__KIND_SEGMENT) {
            rc = cpa_send(reply, ticket, CPA_V2_RESULT, tmpl, NULL, 0);
        } else {
            Cpa__Failure failure = CPA__FAILURE__INIT;
            failure.code = "invalid_request";
            failure.message = "request body field is required";
            uint8_t buffer[96];
            size_t size = cpa__failure__get_packed_size(&failure);
            if (size <= sizeof(buffer)) {
                cpa__failure__pack(&failure, buffer);
                rc = cpa_send(reply, ticket, CPA_V2_FAILURE, (cpa_view_v2){buffer, size}, NULL, 0);
            }
        }
        goto done;
    }
    if (method == 9 || method == 12) {
        slot = field(object(output->fields, "Auth"), "StorageJSON");
    } else if (method == 24 || method == 27 || method == 50) {
        int exec = method == 24;
        char *a = json_escape(exec ? text_field(r, "Model", "plugin-example-c-model") : text_field(r, "Method", "GET"));
        char *b = json_escape(exec ? text_field(r, "Format", "chat-completions") : text_field(r, "URL", text_field(r, "Path", "/v0/resource/plugins/example-c/status")));
        if (a && b) body = format_string(exec ? "{\"id\":\"plugin-example-c\",\"object\":\"chat.completion\",\"model\":\"%s\",\"format\":\"%s\"}" : "{\"plugin\":\"example-c\",\"method\":\"%s\",\"target\":\"%s\"}", a, b);
        free(a); free(b);
        slot = field(output->fields, exec ? "Payload" : "Body");
    } else if (method == 26) {
        body = format_string("{\"total_tokens\":%llu}", (unsigned long long)((raw.len + 3) / 4));
        slot = field(output->fields, "Payload");
    } else if (method == 45) {
        Cpa__Record *config = object(r, "Config");
        Cpa__Value *budget = field(config, "Budget");
        body = inject_thinking(raw.ptr ? raw.ptr : (const uint8_t *)"", raw.len, text_field(config, "Mode", ""),
            budget && budget->kind_case == CPA__VALUE__KIND_INTEGER ? budget->integer : 0, text_field(config, "Level", ""));
        slot = field(output->fields, "Body");
    } else if (method == 46) {
        field(output->fields, "Count")->integer = atomic_fetch_add(&usage, 1) + 1;
    }
    if (method != 9 && method != 12 && method != 46 && !body) goto done;
    if (body) raw = (cpa_view_v2){(const uint8_t *)body, strlen(body)};
    if (slot) slot->segment->length = raw.len;
    size_t n = cpa__message__get_packed_size(output);
    uint8_t *bytes = malloc(n);
    if (bytes) {
        cpa__message__pack(output, bytes);
        rc = cpa_send(reply, ticket, CPA_V2_RESULT, (cpa_view_v2){bytes, n}, slot ? &raw : NULL, slot ? 1 : 0);
        free(bytes);
    }
done:
    free(body);
    cpa__message__free_unpacked(input, NULL);
    cpa__message__free_unpacked(output, NULL);
    return rc;
}
