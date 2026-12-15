package auth

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
)

// codexLikeStatusError mirrors the Codex executor's statusErr: StatusCode() plus
// an Error() that returns the raw upstream JSON body. The real type is
// unexported in internal/runtime/executor, so an equivalent is used here.
type codexLikeStatusError struct {
	code int
	body string
}

func (e codexLikeStatusError) StatusCode() int { return e.code }
func (e codexLikeStatusError) Error() string   { return e.body }

func codexUsageLimitBody(resetsAt int64, resetsIn int64) string {
	return `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","resets_at":` +
		strconv.FormatInt(resetsAt, 10) + `,"resets_in_seconds":` + strconv.FormatInt(resetsIn, 10) + `}}`
}

func TestPoolCooldownTerminalErrorRewritesCodexResetFields(t *testing.T) {
	now := time.Now()
	cause := codexLikeStatusError{code: http.StatusTooManyRequests, body: codexUsageLimitBody(now.Add(8*time.Minute).Unix(), 480)}
	deadline := now.Add(5 * time.Minute)
	err := &poolCooldownTerminalError{cause: cause, deadline: deadline}

	body := err.Error()
	if !ojson.Valid(body) {
		t.Fatalf("Error() is not valid JSON: %q", body)
	}
	if got := ojson.Get(body, "error.resets_at").Int(); got != deadline.Unix() {
		t.Fatalf("resets_at = %d, want %d", got, deadline.Unix())
	}
	if got := ojson.Get(body, "error.resets_in_seconds").Int(); got < 299 || got > 300 {
		t.Fatalf("resets_in_seconds = %d, want 299..300", got)
	}
	if got := ojson.Get(body, "error.type").String(); got != "usage_limit_reached" {
		t.Fatalf("type = %q, want unchanged", got)
	}
	if got := ojson.Get(body, "error.message").String(); got != "The usage limit has been reached" {
		t.Fatalf("message = %q, want unchanged", got)
	}
	retryAfter, errParse := strconv.Atoi(err.SafeResponseHeaders().Get("Retry-After"))
	if errParse != nil || retryAfter < 295 || retryAfter > 301 {
		t.Fatalf("Retry-After = %q, want about 300", err.SafeResponseHeaders().Get("Retry-After"))
	}
}

func TestPoolCooldownTerminalErrorLeavesBodyWithoutResetFields(t *testing.T) {
	cause := codexLikeStatusError{
		code: http.StatusTooManyRequests,
		body: `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`,
	}
	err := &poolCooldownTerminalError{cause: cause, deadline: time.Now().Add(5 * time.Minute)}
	if got := err.Error(); got != cause.Error() {
		t.Fatalf("Error() = %q, want byte-identical %q", got, cause.Error())
	}
}

func TestPoolCooldownTerminalErrorNoRewriteWhenDeadlineZero(t *testing.T) {
	cause := codexLikeStatusError{code: http.StatusTooManyRequests, body: codexUsageLimitBody(time.Now().Add(8*time.Minute).Unix(), 480)}
	err := &poolCooldownTerminalError{cause: cause}
	if got := err.Error(); got != cause.Error() {
		t.Fatalf("Error() = %q, want unchanged %q", got, cause.Error())
	}
}

func TestPoolCooldownTerminalErrorNonJSONBody(t *testing.T) {
	cause := codexLikeStatusError{code: http.StatusTooManyRequests, body: "rate limited, resets_at soon"}
	err := &poolCooldownTerminalError{cause: cause, deadline: time.Now().Add(5 * time.Minute)}
	if got := err.Error(); got != cause.Error() {
		t.Fatalf("Error() = %q, want unchanged %q", got, cause.Error())
	}
}

func TestRewritePoolDeadlineResetFieldsRoundsSecondsUp(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	deadline := now.Add(300*time.Second + 400*time.Millisecond)
	body := rewritePoolDeadlineResetFields(codexUsageLimitBody(now.Add(8*time.Minute).Unix(), 480), deadline, now)
	if got := ojson.Get(body, "error.resets_in_seconds").Int(); got != 301 {
		t.Fatalf("resets_in_seconds = %d, want 301 (ceil)", got)
	}
	if got := ojson.Get(body, "error.resets_at").Int(); got != deadline.Unix() {
		t.Fatalf("resets_at = %d, want %d", got, deadline.Unix())
	}
	exact := rewritePoolDeadlineResetFields(codexUsageLimitBody(1, 1), now.Add(300*time.Second), now)
	if got := ojson.Get(exact, "error.resets_in_seconds").Int(); got != 300 {
		t.Fatalf("exact resets_in_seconds = %d, want 300", got)
	}
}

func TestRewritePoolDeadlineResetFieldsMatchesRetryAfterHeader(t *testing.T) {
	deadline := time.Now().Add(300*time.Second + 500*time.Millisecond)
	err := &poolCooldownTerminalError{cause: codexLikeStatusError{code: http.StatusTooManyRequests, body: codexUsageLimitBody(1, 1)}, deadline: deadline}
	header := err.SafeResponseHeaders().Get("Retry-After")
	if got := strconv.FormatInt(ojson.Get(err.Error(), "error.resets_in_seconds").Int(), 10); got != header {
		t.Fatalf("resets_in_seconds = %s, Retry-After = %s, want equal", got, header)
	}
}

func TestRewritePoolDeadlineResetFieldsIgnoresTopLevelFields(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	in := `{"resets_at":123,"resets_in_seconds":456,"error":{"message":"x"}}`
	if got := rewritePoolDeadlineResetFields(in, now.Add(time.Minute), now); got != in {
		t.Fatalf("top-level fields rewritten: %q", got)
	}
}
