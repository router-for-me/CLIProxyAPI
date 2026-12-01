package antigravity

import (
	"errors"
	"testing"
	"time"
)

func TestParseAICodeTokenGrant(t *testing.T) {
	const goodFields = `"access_token":"mock-token","scope":"` + AICodeScope + `","expires_in":3600`
	cases := []struct {
		name     string
		body     string
		wantErr  bool
		unusable bool
	}{
		{name: "valid", body: `{` + goodFields + `}`},
		{name: "null error", body: `{` + goodFields + `,"error":null}`},
		{name: "missing scope", body: `{"access_token":"mock-token","expires_in":3600}`, wantErr: true, unusable: true},
		{name: "broader scope", body: `{"access_token":"mock-token","scope":"` + AICodeScope + ` mock-other-scope","expires_in":3600}`, wantErr: true, unusable: true},
		{name: "duplicate scope value", body: `{"access_token":"mock-token","scope":"` + AICodeScope + ` ` + AICodeScope + `","expires_in":3600}`, wantErr: true, unusable: true},
		{name: "non-string token", body: `{"access_token":42,"scope":"` + AICodeScope + `","expires_in":3600}`, wantErr: true},
		{name: "empty token", body: `{"access_token":" ","scope":"` + AICodeScope + `","expires_in":3600}`, wantErr: true, unusable: true},
		{name: "non-positive lifetime", body: `{"access_token":"mock-token","scope":"` + AICodeScope + `","expires_in":0}`, wantErr: true, unusable: true},
		{name: "numeric string lifetime", body: `{"access_token":"mock-token","scope":"` + AICodeScope + `","expires_in":"3600"}`, wantErr: true},
		{name: "fractional lifetime", body: `{"access_token":"mock-token","scope":"` + AICodeScope + `","expires_in":0.5}`, wantErr: true},
		{name: "denial alongside token", body: `{` + goodFields + `,"error":0}`, wantErr: true},
		{name: "duplicate scope key", body: `{` + goodFields + `,"scope":"mock-other-scope"}`, wantErr: true},
		{name: "duplicate token key", body: `{` + goodFields + `,"access_token":"other-token"}`, wantErr: true},
		{name: "non-object response", body: `[{` + goodFields + `}]`, wantErr: true},
		{name: "invalid JSON", body: `{ "access_token":`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			token, lifetime, err := ParseAICodeTokenGrant([]byte(tc.body))
			if (err != nil) != tc.wantErr || errors.Is(err, ErrUnusableAICodeTokenGrant) != tc.unusable {
				t.Fatalf("error = %v, want error=%v and unusable grant=%v", err, tc.wantErr, tc.unusable)
			}
			if tc.wantErr {
				if token != "" || lifetime != 0 {
					t.Fatal("rejected grant returned credential material")
				}
				return
			}
			if token != "mock-token" || lifetime != 3600 {
				t.Fatal("valid grant did not return the expected token and lifetime")
			}
		})
	}
}

func TestAICodeTokenExpiresAt(t *testing.T) {
	startedAt := time.Unix(1800000000, 0)
	if got := AICodeTokenExpiresAt(startedAt, 60); !got.Equal(startedAt.Add(time.Minute)) {
		t.Fatalf("expiry = %v, want one minute from request start", got)
	}
	if got := AICodeTokenExpiresAt(startedAt, 1<<62); !got.Equal(startedAt.Add(24 * time.Hour)) {
		t.Fatalf("expiry = %v, want a cap of one day from request start", got)
	}
}
