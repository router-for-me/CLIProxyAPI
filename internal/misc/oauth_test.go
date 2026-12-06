package misc

import "testing"

func TestParseOAuthCallbackQueryAndURLForms(t *testing.T) {
	for _, input := range []string{
		"code=4/0AX4XfWh123&state=s1",
		"state=s1&code=4/0AX4XfWh123",
		"?code=4/0AX4XfWh123&state=s1",
		"localhost:51121/oauth-callback?code=4/0AX4XfWh123&state=s1",
		"localhost/oauth-callback?code=4/0AX4XfWh123&state=s1",
		"http://localhost:51121/oauth-callback?code=4/0AX4XfWh123&state=s1",
		"http://localhost:51121/oauth-callback#code=4/0AX4XfWh123&state=s1",
	} {
		t.Run(input, func(t *testing.T) {
			callback, err := ParseOAuthCallback(input)
			if err != nil {
				t.Fatalf("ParseOAuthCallback() error = %v", err)
			}
			if callback == nil || callback.Code != "4/0AX4XfWh123" || callback.State != "s1" {
				t.Fatalf("ParseOAuthCallback() = %+v, want code and state preserved", callback)
			}
		})
	}
}

func TestParseOAuthCallbackBareErrorQuery(t *testing.T) {
	callback, err := ParseOAuthCallback("error=access_denied&error_description=See+https://example.test/help&state=s1")
	if err != nil {
		t.Fatalf("ParseOAuthCallback() error = %v", err)
	}
	if callback == nil || callback.Error != "access_denied" || callback.ErrorDescription != "See https://example.test/help" || callback.State != "s1" {
		t.Fatalf("ParseOAuthCallback() = %+v, want error details and state preserved", callback)
	}
}
