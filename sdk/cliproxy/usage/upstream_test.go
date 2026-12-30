package usage

import (
	"net/http"
	"strings"
	"sync"
	"testing"
)

func TestUpstreamObserverOnlyRetainsSafeDestination(t *testing.T) {
	var observer UpstreamObserver
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://name:password@[::1]:8443/team%2Fwest/messages?key=secret#private", strings.NewReader("private body"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer private")
	observer.ObserveHTTP(req)
	first := observer.Snapshot()
	observer.ObserveWebsocket("wss://name:password@ws.example/backend-api/codex/responses?key=secret#private")
	second := observer.Snapshot()
	observer.ObserveRelay("POST", "https://api.example/v1beta/models/gemini:streamGenerateContent?alt=sse&key=secret")
	if want := (UpstreamTarget{"POST /team%2Fwest/messages", "https://[::1]:8443", "http"}); first != want {
		t.Errorf("HTTP destination = %+v, want %+v", first, want)
	}
	if want := (UpstreamTarget{"/backend-api/codex/responses", "wss://ws.example", "websocket"}); second != want {
		t.Errorf("WebSocket destination = %+v, want %+v", second, want)
	}
	if got, want := observer.Snapshot(), (UpstreamTarget{"POST /v1beta/models/gemini:streamGenerateContent", "https://api.example", "websocket_relay"}); got != want {
		t.Errorf("relay destination = %+v, want %+v", got, want)
	}
}

func TestUpstreamObserverDropsUnsafeLastHop(t *testing.T) {
	for _, target := range []string{
		"https://example.com/" + strings.Repeat("dir/", 260),
		"https://" + strings.Repeat("host.", 70) + "example/v1",
		"https://example.com/v1/%73k-test-key/messages",
		"https://example.com/dca:0123456789abcdefghijklmnop/messages",
		"https://example.com/DCA%3Aopaque/messages",
		"https://example.com/devin-session-token$eyJ123/messages",
		"https://example.com/devin-session-token%24opaque/messages",
		"https://example.com/%2573k-test-key/responses",
		"https://example.com/%61pi_key/hidden/messages",
		"https://example.com/v1/messages%3Faccess_token=hidden",
		"https://example.com/v1/token:private/data",
		"https://example.com/client-secret/private/messages",
		"https://example.com/api-keys/private/messages",
		"https://example.com/xai-0123456789abcdef/messages",
		"https://example.com/v1/%00hidden",
		"https://example.com/v1/" + strings.Repeat("A", 96),
		"https://sk-private.example/messages",
		"ftp://example.com/inference", "https:///relative", "/relative", "https://user@", "https://%zz",
	} {
		var observer UpstreamObserver
		observer.ObserveWebsocket("wss://previous.example/responses")
		observer.ObserveRelay("POST", target)
		if got := observer.Snapshot(); got != (UpstreamTarget{}) {
			t.Errorf("unsafe target %q retained %+v", target, got)
		}
	}
}

func TestUpstreamObserverRejectsUnsafeMethods(t *testing.T) {
	for _, method := range []string{"", "POST /extra", "POST\r\n", "sk-private", strings.Repeat("X", 17)} {
		var observer UpstreamObserver
		observer.ObserveRelay(method, "https://example.com/messages")
		if got := observer.Snapshot(); got != (UpstreamTarget{}) {
			t.Errorf("unsafe method %q retained %+v", method, got)
		}
	}
}

func TestUpstreamObserverConcurrentSnapshots(t *testing.T) {
	var observer UpstreamObserver
	httpTarget := UpstreamTarget{"POST /messages", "https://one.example", "websocket_relay"}
	wsTarget := UpstreamTarget{"/responses", "wss://two.example", "websocket"}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for range 50 {
				if i%2 == 0 {
					observer.ObserveRelay("POST", "https://one.example/messages")
				} else {
					observer.ObserveWebsocket("wss://two.example/responses")
				}
				if got := observer.Snapshot(); got != httpTarget && got != wsTarget {
					t.Errorf("mixed destinations: %+v", got)
					return
				}
			}
		})
	}
	wg.Wait()
}
