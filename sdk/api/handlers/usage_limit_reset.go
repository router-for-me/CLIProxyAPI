package handlers

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// usageLimitResetDriftSeconds is how far an upstream reset may differ from the
// trusted deadline before it is treated as describing another credential.
const usageLimitResetDriftSeconds = 60

// alignUsageLimitReset makes a 429 quota error report when capacity actually
// returns: the trusted deadline, which is the earliest recovery across every
// candidate credential.
//
// Codex clients read error.type == "usage_limit_reached" and error.resets_at
// to wait and resume. Two cases broke that:
//   - the body of the last credential tried was passed through, so its reset
//     (possibly days away) was reported instead of the earliest one;
//   - once every credential was cooling down, the model_cooldown body had no
//     type or resets_at, so clients retried and failed with a bare 429.
func alignUsageLimitReset(status int, body []byte, err error, now time.Time) []byte {
	if status != http.StatusTooManyRequests || err == nil || !ojson.ValidBytes(body) {
		return body
	}
	retryAfter, errParse := strconv.Atoi(strings.TrimSpace(coreauth.SafeResponseHeaders(err).Get("Retry-After")))
	if errParse != nil || retryAfter <= 0 {
		return body
	}
	errorNode := ojson.GetBytesNoCopy(body, "error")
	if !errorNode.IsObject() {
		return body
	}

	errType := strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.type").String())
	switch {
	case strings.EqualFold(errType, "usage_limit_reached"):
	case errType == "" && strings.EqualFold(strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.code").String()), "model_cooldown") && isQuotaCooldown(err):
	default:
		return body
	}

	resetsAt := now.Unix() + int64(retryAfter)
	doc := ojson.NewDoc(body)
	if errSet := doc.Set("error.type", "usage_limit_reached"); errSet != nil {
		return body
	}
	if previous := ojson.GetBytesNoCopy(body, "error.resets_at"); previous.Exists() {
		if drift := previous.Int() - resetsAt; drift > usageLimitResetDriftSeconds || drift < -usageLimitResetDriftSeconds {
			// The window length belongs to the credential that produced the body.
			if errDel := doc.Delete("error.limit_window_minutes"); errDel != nil {
				return body
			}
		}
	}
	if errSet := doc.Set("error.resets_at", resetsAt); errSet != nil {
		return body
	}
	if errSet := doc.Set("error.resets_in_seconds", retryAfter); errSet != nil {
		return body
	}
	return doc.Bytes()
}

func isQuotaCooldown(err error) bool {
	type quotaCooldownMarker interface {
		IsQuotaCooldown() bool
	}
	var marker quotaCooldownMarker
	return errors.As(err, &marker) && marker != nil && marker.IsQuotaCooldown()
}
