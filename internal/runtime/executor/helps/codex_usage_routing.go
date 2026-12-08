package helps

import (
	"fmt"
	"math"
	"net/http"
	"strconv"

	"github.com/MoeForge/moego/ojson"
)

// ParseCodexUsageRoutingHeaders normalizes the usage endpoint's window names
// and duration units into the same snapshot used by HTTP and websocket events.
func ParseCodexUsageRoutingHeaders(body []byte) (http.Header, error) {
	if !ojson.ValidBytes(body) {
		return nil, fmt.Errorf("codex routing quota: invalid JSON")
	}
	limits := ojson.GetBytes(body, "rate_limit")
	if !limits.IsObject() {
		return nil, fmt.Errorf("codex routing quota: missing rate_limit")
	}
	headers := make(http.Header)
	for _, field := range []struct{ json, header string }{{"allowed", "Allowed"}, {"limit_reached", "Limit-Reached"}} {
		if value := limits.Get(field.json); value.Type == ojson.True || value.Type == ojson.False {
			headers.Set("X-Codex-"+field.header, value.String())
		}
	}
	for _, field := range []struct{ json, header string }{{"primary_window", "Primary"}, {"secondary_window", "Secondary"}} {
		window := limits.Get(field.json)
		used, seconds, reset := window.Get("used_percent"), window.Get("limit_window_seconds"), window.Get("reset_at")
		if used.Type != ojson.Number || math.IsNaN(used.Float()) || math.IsInf(used.Float(), 0) || used.Float() < 0 || used.Float() > 100 ||
			seconds.Type != ojson.Number || seconds.Int() <= 0 || seconds.Int()%60 != 0 || reset.Type != ojson.Number || reset.Int() <= 0 {
			continue
		}
		prefix := "X-Codex-" + field.header + "-"
		headers.Set(prefix+"Used-Percent", used.String())
		headers.Set(prefix+"Window-Minutes", strconv.FormatInt(seconds.Int()/60, 10))
		headers.Set(prefix+"Reset-At", reset.String())
	}
	if len(headers) == 0 {
		return nil, fmt.Errorf("codex routing quota: missing usable limits")
	}
	return headers, nil
}
