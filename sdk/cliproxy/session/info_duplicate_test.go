package session

import (
	"net/http"
	"testing"
)

func TestDuplicateMetadataKeysPreserveSessionLookup(t *testing.T) {
	tests := []struct {
		name         string
		headers      http.Header
		payload      string
		wantOK       bool
		sessionID    string
		parentID     string
		wantExplicit bool
	}{
		{
			name:         "top-level duplicate metadata first missing session_id does not fall through",
			payload:      `{"metadata":{},"metadata":{"session_id":"child"}}`,
			wantOK:       false,
			wantExplicit: false,
		},
		{
			name:         "nested request duplicate metadata first missing session_id does not fall through",
			payload:      `{"request":{"metadata":{},"metadata":{"session_id":"child"}}}`,
			wantOK:       false,
			wantExplicit: false,
		},
		{
			name:         "parent with header session does not fall through to 2nd duplicate metadata",
			headers:      http.Header{"X-Session-Id": {"child"}},
			payload:      `{"metadata":{},"metadata":{"parent_session_id":"parent"}}`,
			wantOK:       true,
			sessionID:    "header:child",
			parentID:     "",
			wantExplicit: true,
		},
		{
			name:         "duplicate metadata first missing user_id does not fall through",
			payload:      `{"metadata":{},"metadata":{"user_id":"user_1_session_abc-123"}}`,
			wantOK:       false,
			wantExplicit: false,
		},
		{
			name:         "duplicate inner session_id inside first metadata stops at empty first value",
			payload:      `{"metadata":{"session_id":"","session_id":"second"}}`,
			wantOK:       false,
			wantExplicit: false,
		},
		{
			name:         "top-level duplicate metadata first wins",
			payload:      `{"metadata":{"session_id":"first"},"metadata":{"session_id":"second"}}`,
			wantOK:       true,
			sessionID:    "session:first",
			wantExplicit: true,
		},
		{
			name:         "nested request duplicate metadata first wins",
			payload:      `{"request":{"metadata":{"session_id":"first"},"metadata":{"session_id":"second"}}}`,
			wantOK:       true,
			sessionID:    "session:first",
			wantExplicit: true,
		},
		{
			name:         "parent with header session uses first metadata parent_session_id",
			headers:      http.Header{"X-Session-Id": {"child"}},
			payload:      `{"metadata":{"parent_session_id":"first-parent"},"metadata":{"parent_session_id":"second-parent"}}`,
			wantOK:       true,
			sessionID:    "header:child",
			parentID:     "header:first-parent",
			wantExplicit: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			info, ok := ExtractSessionInfo(test.headers, []byte(test.payload), nil)
			if ok != test.wantOK || info.SessionID != test.sessionID || info.ParentSessionID != test.parentID {
				t.Fatalf("ExtractSessionInfo() = (%+v, %v), want ok=%v session=%q parent=%q", info, ok, test.wantOK, test.sessionID, test.parentID)
			}
			if got := hasExplicitSession(test.headers, []byte(test.payload)); got != test.wantExplicit {
				t.Fatalf("hasExplicitSession() = %v, want %v", got, test.wantExplicit)
			}
		})
	}
}
