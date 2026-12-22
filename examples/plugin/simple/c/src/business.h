#include <ctype.h>
#include <stdarg.h>
#include <stdio.h>
#include <string.h>
#include <stdlib.h>

static char* format_string(const char* format, ...) {
    va_list args;
    va_start(args, format);
    va_list args_copy;
    va_copy(args_copy, args);
    int len = vsnprintf(NULL, 0, format, args);
    va_end(args);
    if (len < 0) {
        va_end(args_copy);
        return NULL;
    }
    char* out = (char*)malloc((size_t)len + 1);
    if (out == NULL) {
        va_end(args_copy);
        return NULL;
    }
    vsnprintf(out, (size_t)len + 1, format, args_copy);
    va_end(args_copy);
    return out;
}

static char* json_escape(const char* value) {
    if (value == NULL) {
        return format_string("");
    }
    size_t len = strlen(value);
    char* out = (char*)malloc((len * 2) + 1);
    if (out == NULL) {
        return NULL;
    }
    size_t pos = 0;
    for (size_t i = 0; i < len; i++) {
        unsigned char c = (unsigned char)value[i];
        if (c == '"' || c == '\\') {
            out[pos++] = '\\';
            out[pos++] = (char)c;
        } else if (c == '\n') {
            out[pos++] = '\\';
            out[pos++] = 'n';
        } else if (c == '\r') {
            out[pos++] = '\\';
            out[pos++] = 'r';
        } else if (c == '\t') {
            out[pos++] = '\\';
            out[pos++] = 't';
        } else if (c < 0x20) {
            out[pos++] = ' ';
        } else {
            out[pos++] = (char)c;
        }
    }
    out[pos] = '\0';
    return out;
}

static char* inject_thinking(const uint8_t* body, size_t body_len, const char* mode, long budget, const char* level) {
    char* body_text = (char*)malloc(body_len + 1);
    if (body_text == NULL) {
        return NULL;
    }
    memcpy(body_text, body, body_len);
    body_text[body_len] = '\0';
    char* mode_escaped = json_escape(mode == NULL ? "" : mode);
    char* level_escaped = json_escape(level == NULL ? "" : level);
    size_t start = 0;
    while (body_text[start] != '\0' && isspace((unsigned char)body_text[start])) {
        start++;
    }
    size_t end = strlen(body_text);
    while (end > start && isspace((unsigned char)body_text[end - 1])) {
        end--;
    }
    char* out = NULL;
    if (end > start + 1 && body_text[start] == '{' && body_text[end - 1] == '}') {
        int has_fields = 0;
        for (size_t i = start + 1; i < end - 1; i++) {
            if (!isspace((unsigned char)body_text[i])) {
                has_fields = 1;
                break;
            }
        }
        out = format_string(
            "%.*s%s\"plugin_example_thinking\":{\"mode\":\"%s\",\"budget\":%ld,\"level\":\"%s\"}}",
            (int)(end - 1 - start),
            body_text + start,
            has_fields ? "," : "",
            mode_escaped == NULL ? "" : mode_escaped,
            budget,
            level_escaped == NULL ? "" : level_escaped);
    } else {
        char* escaped_body = json_escape(body_text);
        out = format_string(
            "{\"original_body\":\"%s\",\"plugin_example_thinking\":{\"mode\":\"%s\",\"budget\":%ld,\"level\":\"%s\"}}",
            escaped_body == NULL ? "" : escaped_body,
            mode_escaped == NULL ? "" : mode_escaped,
            budget,
            level_escaped == NULL ? "" : level_escaped);
        free(escaped_body);
    }
    free(body_text);
    free(mode_escaped);
    free(level_escaped);
    return out;
}
