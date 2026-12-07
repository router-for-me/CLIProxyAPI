package home

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestHomeAICodeTokenRejectsOversizedReadOnlyResponse(t *testing.T) {
	payload := `{"access_token":"mock-access-token","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode","verified_grant_scope":"account-grant","padding":"` + strings.Repeat("x", maxHomeAICodeTokenResponseBytes) + `"}`
	client, commands := newRedisCommandTestClient(t, func(args []string) string {
		switch strings.ToUpper(args[0]) {
		case "HELLO":
			return "%2\r\n$6\r\nserver\r\n$5\r\nredis\r\n$5\r\nproto\r\n:3\r\n"
		case "GET":
			return fmt.Sprintf("$%d\r\n%s\r\n", len(payload), payload)
		default:
			return "+OK\r\n"
		}
	})
	if token, expires, err := client.GetAntigravityAICodeToken(t.Context(), "mock-index", "account-grant", ""); token != "" || expires != 0 || !errors.Is(err, errHomeAICodeTokenResponseLimit) {
		t.Fatalf("oversized Home response was not rejected: %v", err)
	}
	gets := 0
	for _, args := range commands.All() {
		switch strings.ToUpper(args[0]) {
		case "GET":
			gets++
		case "HELLO", "CLIENT":
		default:
			t.Fatalf("unexpected Home command %q", args[0])
		}
	}
	if gets != 1 {
		t.Fatalf("GET commands = %d, want 1", gets)
	}
}
