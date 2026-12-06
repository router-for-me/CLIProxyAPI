package helps

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	homekv "github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type fakeClaudeCredentialDevicePoolKV struct {
	values  map[string][]byte
	setOpts []homekv.KVSetOptions
}

func (fake *fakeClaudeCredentialDevicePoolKV) KVGet(_ context.Context, key string) ([]byte, bool, error) {
	value, found := fake.values[key]
	return bytes.Clone(value), found, nil
}

func (fake *fakeClaudeCredentialDevicePoolKV) KVSet(_ context.Context, key string, value []byte, opts homekv.KVSetOptions) (bool, error) {
	_, found := fake.values[key]
	if (opts.NX && found) || (opts.XX && !found) {
		return false, nil
	}
	fake.values[key] = bytes.Clone(value)
	fake.setOpts = append(fake.setOpts, opts)
	return true, nil
}

func TestClaudeAgentSessionUUIDPreservesNativeSession(t *testing.T) {
	const sessionID = "11111111-2222-4333-8444-555555555555"
	got := ClaudeAgentSessionUUIDForRequest(http.Header{"X-Claude-Code-Session-Id": {sessionID}}, nil, nil, true)
	if got != sessionID {
		t.Fatalf("ClaudeAgentSessionUUIDForRequest() = %q, want native session %q", got, sessionID)
	}
}

func TestClaudeAgentSessionUUIDIgnoresUnconfirmedClaudeSignals(t *testing.T) {
	const nativeSessionID = "11111111-2222-4333-8444-555555555555"
	metadata := map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: "non-native-conversation"}
	got := ClaudeAgentSessionUUIDForRequest(
		http.Header{"X-Claude-Code-Session-Id": {nativeSessionID}},
		[]byte(`{"metadata":{"user_id":"{\"device_id\":\"0000000000000000000000000000000000000000000000000000000000000000\",\"session_id\":\"11111111-2222-4333-8444-555555555555\"}"}}`),
		nil,
		false,
		metadata,
	)
	if got == nativeSessionID {
		t.Fatalf("ClaudeAgentSessionUUIDForRequest() = native session %q for unconfirmed caller", got)
	}
	if repeated := ClaudeAgentSessionUUIDForRequest(nil, nil, nil, false, metadata); repeated != got {
		t.Fatalf("derived session changed: first=%q repeated=%q", got, repeated)
	}
}

func assertClaudeSessionUUIDv4(t *testing.T, label, value string) {
	t.Helper()
	parsed, errParse := uuid.Parse(value)
	if errParse != nil {
		t.Fatalf("%s = %q: invalid UUID: %v", label, value, errParse)
	}
	if parsed.Version() != 4 {
		t.Fatalf("%s = %q: UUID version = %d, want 4", label, value, parsed.Version())
	}
	if parsed.Variant() != uuid.RFC4122 {
		t.Fatalf("%s = %q: UUID variant = %v, want RFC4122", label, value, parsed.Variant())
	}
}

func TestClaudeDatePinConversationPrecedence(t *testing.T) {
	const sessionID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	for _, test := range []struct {
		name      string
		headers   http.Header
		payload   string
		execution string
		want      string
	}{
		{name: "Pi session", want: "clientreq:pi-session"},
		{name: "Pi outranks execution without a valid Claude UUID", headers: http.Header{"X-Claude-Code-Session-Id": {"invalid-uuid"}}, execution: "execution-session", want: "clientreq:pi-session"},
		{name: "generic session outranks Claude", headers: http.Header{"X-Session-ID": {"explicit"}, "X-Claude-Code-Session-Id": {sessionID}}, want: "header:explicit"},
		{name: "execution outranks Claude and Pi", headers: http.Header{"X-Claude-Code-Session-Id": {sessionID}}, execution: "execution-session", want: "execution:execution-session"},
		{name: "execution outranks nested Claude metadata", payload: `{"request":{"metadata":{"user_id":"user_test_acc__session_` + sessionID + `"}}}`, execution: "execution-session", want: "execution:execution-session"},
		{name: "Claude outranks Pi", headers: http.Header{"X-Claude-Code-Session-Id": {sessionID}}, want: "claude:" + sessionID},
		{name: "Responses conversation outranks cache and Pi", payload: `{"prompt_cache_key":"shared-prefix","conversation":{"id":"body-session"}}`, want: "conv:body-session"},
	} {
		t.Run(test.name, func(t *testing.T) {
			headers := test.headers.Clone()
			if headers == nil {
				headers = make(http.Header)
			}
			headers.Set("X-Client-Request-Id", "pi-session")
			metadata := map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: test.execution}
			got := ClaudeDatePinSessionForRequest(headers, []byte(test.payload), nil, false, metadata)
			if want := claudeDatePinUUID(test.want); got.ID != want {
				t.Errorf("date pin session = %+v, want writable key %q (%s)", got, want, test.want)
			}
		})
	}
}

func TestClaudeCompatibleSessionCanonicalizesUUIDAcrossSources(t *testing.T) {
	const sessionID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	auth := &cliproxyauth.Auth{ID: "credential-one"}
	for _, agentID := range []string{"main", "Worker:One"} {
		t.Run(agentID, func(t *testing.T) {
			headers := http.Header{}
			headers.Set("X-Claude-Code-Session-Id", strings.ToUpper(sessionID))
			headers.Set("X-Claude-Code-Agent-Id", agentID)
			doc := ojson.NewDocString(`{"metadata":{}}`)
			const metadataSession = `{"session_id":"` + sessionID + `","agent_id":"`
			if errSet := doc.Set("metadata.user_id", metadataSession+agentID+`"}`); errSet != nil {
				t.Fatal(errSet)
			}
			payload := doc.Bytes()
			headerUUID := ClaudeAgentSessionUUIDForRequestWithCredential(headers, nil, nil, false, auth, "")
			metadataUUID := ClaudeAgentSessionUUIDForRequestWithCredential(nil, payload, nil, false, auth, "")
			assertClaudeSessionUUIDv4(t, "compatible session", headerUUID)
			if headerUUID != metadataUUID || headerUUID == sessionID {
				t.Errorf("proxy UUIDs from header and metadata = %q and %q, want the same derived UUID", headerUUID, metadataUUID)
			}
			otherUUID := ClaudeAgentSessionUUIDForRequestWithCredential(headers, nil, nil, false, &cliproxyauth.Auth{ID: "credential-two"}, "")
			if headerUUID == otherUUID {
				t.Errorf("proxy UUID collided across credentials: %q", headerUUID)
			}
			want := "claude:" + sessionID
			if agentID != "main" {
				want += ":agent:" + agentID
			}
			headerKey := ClaudeDatePinSessionForRequest(headers, nil, nil, false)
			metadataKey := ClaudeDatePinSessionForRequest(nil, payload, nil, false)
			if headerKey.ID != claudeDatePinUUID(want) || metadataKey != headerKey {
				t.Errorf("date pin sessions = %+v and %+v, want key for %q", headerKey, metadataKey, want)
			}
		})
	}
}

func TestClaudeCompatibleSessionCanonicalizesLegacyUUIDWithMalformedHeader(t *testing.T) {
	const sessionID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	headers := http.Header{"X-Claude-Code-Session-Id": {"invalid-uuid"}}
	legacyPayload := func(id string) []byte {
		return []byte(`{"metadata":{"user_id":"user_test_acc__session_` + id + `"}}`)
	}
	lower, upper := legacyPayload(sessionID), legacyPayload(strings.ToUpper(sessionID))
	lowerPin := ClaudeDatePinSessionForRequest(headers, lower, nil, false)
	upperPin := ClaudeDatePinSessionForRequest(headers, upper, nil, false)
	if lowerPin.ID != sessionID || upperPin != lowerPin {
		t.Errorf("date pins from lowercase and uppercase metadata = %+v and %+v, want %q", lowerPin, upperPin, sessionID)
	}
	lowerUUID := ClaudeAgentSessionUUIDForRequest(headers, lower, nil, false)
	upperUUID := ClaudeAgentSessionUUIDForRequest(headers, upper, nil, false)
	if lowerUUID == "" || lowerUUID == sessionID || upperUUID != lowerUUID {
		t.Errorf("proxy UUIDs from lowercase and uppercase metadata = %q and %q, want the same derived UUID", lowerUUID, upperUUID)
	}
}

func TestClaudeAgentSessionUUIDUsesExecutionAndDerivedIdentity(t *testing.T) {
	tests := []struct {
		name     string
		metadata map[string]any
	}{
		{
			name:     "execution session",
			metadata: map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: "agent-run-1"},
		},
		{
			name:     "derived session",
			metadata: map[string]any{cliproxyexecutor.DerivedSessionIDMetadataKey: "ctx:v1:conversation-root"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			first := ClaudeAgentSessionUUID(nil, nil, nil, test.metadata)
			second := ClaudeAgentSessionUUID(nil, nil, nil, test.metadata)
			if first == "" || first != second {
				t.Fatalf("session UUIDs = %q and %q, want equal non-empty values", first, second)
			}
			assertClaudeSessionUUIDv4(t, test.name, first)
		})
	}
}

func TestClaudeAgentSessionUUIDForRequestWithCredential(t *testing.T) {
	metadata := map[string]any{cliproxyexecutor.DerivedSessionIDMetadataKey: "ctx:v1:shared-conversation"}
	authA := &cliproxyauth.Auth{
		ID: "cred-a",
		Metadata: map[string]any{
			"account_uuid": "11111111-1111-4111-8111-111111111111",
		},
	}
	authB := &cliproxyauth.Auth{
		ID: "cred-b",
		Metadata: map[string]any{
			"account_uuid": "22222222-2222-4222-8222-222222222222",
		},
	}

	sidA1 := ClaudeAgentSessionUUIDForRequestWithCredential(nil, nil, nil, false, authA, "token-a-1", metadata)
	sidA2 := ClaudeAgentSessionUUIDForRequestWithCredential(nil, nil, nil, false, authA, "token-a-refreshed", metadata)
	sidB1 := ClaudeAgentSessionUUIDForRequestWithCredential(nil, nil, nil, false, authB, "token-b-1", metadata)
	assertClaudeSessionUUIDv4(t, "authA", sidA1)
	assertClaudeSessionUUIDv4(t, "authB", sidB1)
	if sidA1 != sidA2 {
		t.Fatalf("authA session drifted after token refresh: before=%q after=%q", sidA1, sidA2)
	}
	if sidA1 == sidB1 {
		t.Fatalf("different credentials produced identical session_id %q", sidA1)
	}

	// Account UUID fallback separates credentials when auth.ID and auth.Index are empty.
	accountOnlyA := &cliproxyauth.Auth{Metadata: map[string]any{"account_uuid": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}}
	accountOnlyB := &cliproxyauth.Auth{Metadata: map[string]any{"account_uuid": "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"}}
	sidAcctA := ClaudeAgentSessionUUIDForRequestWithCredential(nil, nil, nil, false, accountOnlyA, "", metadata)
	sidAcctB := ClaudeAgentSessionUUIDForRequestWithCredential(nil, nil, nil, false, accountOnlyB, "", metadata)
	assertClaudeSessionUUIDv4(t, "accountOnlyA", sidAcctA)
	assertClaudeSessionUUIDv4(t, "accountOnlyB", sidAcctB)
	if sidAcctA == sidAcctB {
		t.Fatalf("different account_uuid credentials produced identical session_id %q", sidAcctA)
	}

	// API key fallback separates anonymous credentials when auth metadata is empty.
	sidKeyA := ClaudeAgentSessionUUIDForRequestWithCredential(nil, nil, nil, false, &cliproxyauth.Auth{}, "sk-ant-api-a", metadata)
	sidKeyB := ClaudeAgentSessionUUIDForRequestWithCredential(nil, nil, nil, false, &cliproxyauth.Auth{}, "sk-ant-api-b", metadata)
	assertClaudeSessionUUIDv4(t, "keyA", sidKeyA)
	assertClaudeSessionUUIDv4(t, "keyB", sidKeyB)
	if sidKeyA == sidKeyB {
		t.Fatalf("different API keys produced identical session_id %q", sidKeyA)
	}

	// Confirmed native Claude Code callers keep their native session ID verbatim.
	const nativeSession = "33333333-4444-4555-8666-777777777777"
	gotNativeA := ClaudeAgentSessionUUIDForRequestWithCredential(http.Header{"X-Claude-Code-Session-Id": {nativeSession}}, nil, nil, true, authA, "token-a-1", metadata)
	gotNativeB := ClaudeAgentSessionUUIDForRequestWithCredential(http.Header{"X-Claude-Code-Session-Id": {nativeSession}}, nil, nil, true, authB, "token-b-1", metadata)
	if gotNativeA != nativeSession || gotNativeB != nativeSession {
		t.Fatalf("confirmed native session = (%q, %q), want %q", gotNativeA, gotNativeB, nativeSession)
	}

	// Without explicit or derived session metadata, turn 1 and turn 2 must still
	// share the same per-credential UUIDv4 anchored on the initial conversation root.
	turn1 := []byte(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"turn one prompt"}]}`)
	turn2 := []byte(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"turn one prompt"},{"role":"assistant","content":"assistant reply"},{"role":"user","content":"turn two prompt"}]}`)
	sidTurn1A := ClaudeAgentSessionUUIDForRequestWithCredential(nil, turn1, turn1, false, authA, "token-a-1")
	sidTurn2A := ClaudeAgentSessionUUIDForRequestWithCredential(nil, turn2, turn2, false, authA, "token-a-1")
	sidTurn1B := ClaudeAgentSessionUUIDForRequestWithCredential(nil, turn1, turn1, false, authB, "token-b-1")
	assertClaudeSessionUUIDv4(t, "turn1A", sidTurn1A)
	assertClaudeSessionUUIDv4(t, "turn1B", sidTurn1B)
	if sidTurn1A != sidTurn2A {
		t.Fatalf("unconfirmed session drifted between turn 1 and turn 2: turn1=%q turn2=%q", sidTurn1A, sidTurn2A)
	}
	if sidTurn1A == sidTurn1B {
		t.Fatalf("unconfirmed turn 1 session collided across credentials: %q", sidTurn1A)
	}

	// Explicit date pin keys preserve the legacy SHA-1 derivation.
	const headerSess = "legacy-upgrade-session"
	wantLegacyKey := uuid.NewSHA1(uuid.NameSpaceOID, []byte("cli-proxy-api\x00claude\x00agent-conversation\x00header:"+headerSess)).String()
	gotDatePin := ClaudeDatePinSessionForRequest(http.Header{"X-Session-ID": {headerSess}}, turn1, turn1, false)
	if gotDatePin.ID != wantLegacyKey {
		t.Fatalf("ClaudeDatePinSessionForRequest() = %+v, want writable legacy key %q", gotDatePin, wantLegacyKey)
	}
	if got := ClaudeDatePinSessionForRequest(nil, turn2, turn2, false); got.ID != "" {
		t.Fatalf("implicit conversation resolved an explicit date pin: %+v", got)
	}
}

func TestEnsureClaudeCredentialDevicePoolRequiredMigratesHomeKVToOne(t *testing.T) {
	auth := &cliproxyauth.Auth{ID: "legacy-five-device-credential", Metadata: map[string]any{}}
	key := "cpa:claude:credential-device-pool:" + homekv.HashKeyPart(auth.EnsureIndex())
	legacy := []string{
		"0000000000000000000000000000000000000000000000000000000000000000",
		"1111111111111111111111111111111111111111111111111111111111111111",
		"2222222222222222222222222222222222222222222222222222222222222222",
		"3333333333333333333333333333333333333333333333333333333333333333",
		"4444444444444444444444444444444444444444444444444444444444444444",
	}
	rawLegacy, errMarshal := json.Marshal(legacy)
	if errMarshal != nil {
		t.Fatalf("marshal legacy device pool: %v", errMarshal)
	}
	fake := &fakeClaudeCredentialDevicePoolKV{values: map[string][]byte{key: rawLegacy}}
	previousClient := currentClaudeCredentialDevicePoolKVClient
	currentClaudeCredentialDevicePoolKVClient = func() (claudeCredentialDevicePoolKVClient, bool, error) {
		return fake, true, nil
	}
	t.Cleanup(func() { currentClaudeCredentialDevicePoolKVClient = previousClient })

	deviceIDs, errEnsure := EnsureClaudeCredentialDevicePoolRequired(context.Background(), auth)
	if errEnsure != nil {
		t.Fatalf("EnsureClaudeCredentialDevicePoolRequired() error = %v", errEnsure)
	}
	want := []string{legacy[0]}
	if len(deviceIDs) != 1 || deviceIDs[0] != want[0] {
		t.Fatalf("device IDs = %#v, want %#v", deviceIDs, want)
	}
	if len(fake.setOpts) != 1 || !fake.setOpts[0].XX || fake.setOpts[0].NX || fake.setOpts[0].EX != 0 || fake.setOpts[0].PX != 0 {
		t.Fatalf("Home KV set options = %#v, want one persistent XX rewrite", fake.setOpts)
	}
	var stored []string
	if errUnmarshal := json.Unmarshal(fake.values[key], &stored); errUnmarshal != nil {
		t.Fatalf("decode canonical Home KV pool: %v", errUnmarshal)
	}
	if len(stored) != 1 || stored[0] != want[0] {
		t.Fatalf("Home KV device IDs = %#v, want %#v", stored, want)
	}
	if !claudeauth.HasCanonicalDeviceIDPool(auth.Metadata[claudeauth.ClaudeDeviceIDsMetadataKey]) {
		t.Fatalf("auth metadata device pool = %#v, want canonical single device", auth.Metadata[claudeauth.ClaudeDeviceIDsMetadataKey])
	}
}

func TestApplyClaudeCredentialMetadataUsesCredentialDeviceAndPreservesExtras(t *testing.T) {
	deviceIDs := []string{
		"0000000000000000000000000000000000000000000000000000000000000000",
	}
	auth := &cliproxyauth.Auth{Metadata: map[string]any{
		"account_uuid":                        "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		claudeauth.ClaudeDeviceIDsMetadataKey: deviceIDs,
	}}
	const sessionID = "11111111-2222-4333-8444-555555555555"
	body := []byte(`{"messages":[{"role":"user","content":"x"}],"metadata":{"user_id":"{\"device_id\":\"ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff\",\"account_uuid\":\"downstream-account\",\"session_id\":\"downstream-session\",\"parent_session_id\":\"parent-1\",\"extra\":true}"}}`)

	updated, selectedDevice, errApply := ApplyClaudeCredentialMetadata(body, auth, sessionID)
	if errApply != nil {
		t.Fatalf("ApplyClaudeCredentialMetadata() error = %v", errApply)
	}
	userID := ojson.GetBytes(updated, "metadata.user_id").String()
	if got := ojson.Get(userID, "device_id").String(); got != selectedDevice {
		t.Fatalf("device_id = %q, want selected %q", got, selectedDevice)
	}
	if got := ojson.Get(userID, "account_uuid").String(); got != "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa" {
		t.Fatalf("account_uuid = %q, want credential account", got)
	}
	if got := ojson.Get(userID, "session_id").String(); got != sessionID {
		t.Fatalf("session_id = %q, want %q", got, sessionID)
	}
	if got := ojson.Get(userID, "parent_session_id").String(); got != "parent-1" {
		t.Fatalf("parent_session_id = %q, want preserved", got)
	}
	if !ojson.Get(userID, "extra").Bool() {
		t.Fatal("extra metadata was not preserved")
	}
	wantPrefix := `{"device_id":"` + selectedDevice + `","account_uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","session_id":"` + sessionID + `"`
	if !strings.HasPrefix(userID, wantPrefix) {
		t.Fatalf("metadata.user_id = %q, want credential identity fields first", userID)
	}
}

func TestApplyClaudeCredentialMetadataRejectsDuplicateIdentityContainers(t *testing.T) {
	auth := &cliproxyauth.Auth{Metadata: map[string]any{
		"account_uuid": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		claudeauth.ClaudeDeviceIDsMetadataKey: []string{
			"0000000000000000000000000000000000000000000000000000000000000000",
		},
	}}
	const sessionID = "11111111-2222-4333-8444-555555555555"
	tests := []struct {
		name string
		body string
	}{
		{
			name: "invalid request JSON",
			body: `{"messages":[],"metadata":`,
		},
		{
			name: "duplicate top-level metadata",
			body: `{"messages":[],"metadata":{"user_id":"{}"},"metadata":{"user_id":"{}"}}`,
		},
		{
			name: "duplicate metadata user ID",
			body: `{"messages":[],"metadata":{"user_id":"{}","user_id":"{}"}}`,
		},
		{
			name: "duplicate encoded account UUID",
			body: `{"messages":[],"metadata":{"user_id":"{\"account_uuid\":\"first\",\"account_uuid\":\"last\"}"}}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, _, errApply := ApplyClaudeCredentialMetadata([]byte(test.body), auth, sessionID)
			if errApply == nil {
				t.Fatal("ApplyClaudeCredentialMetadata() error = nil, want duplicate-key rejection")
			}
			var requestErr cliproxyexecutor.RequestScopedError
			if !errors.As(errApply, &requestErr) || requestErr == nil || !requestErr.IsRequestScoped() {
				t.Fatalf("ApplyClaudeCredentialMetadata() error = %T %v, want request-scoped", errApply, errApply)
			}
			var statusErr interface{ StatusCode() int }
			if !errors.As(errApply, &statusErr) || statusErr.StatusCode() != http.StatusBadRequest {
				t.Fatalf("ApplyClaudeCredentialMetadata() error = %T %v, want HTTP 400", errApply, errApply)
			}

			doc := ojson.NewDoc([]byte(test.body))
			_, errApplyDoc := ApplyClaudeCredentialMetadataDoc(doc, auth, sessionID)
			if errApplyDoc == nil {
				t.Fatal("ApplyClaudeCredentialMetadataDoc() error = nil, want duplicate-key rejection")
			}
			if !errors.As(errApplyDoc, &requestErr) || requestErr == nil || !requestErr.IsRequestScoped() {
				t.Fatalf("ApplyClaudeCredentialMetadataDoc() error = %T %v, want request-scoped", errApplyDoc, errApplyDoc)
			}
			if !errors.As(errApplyDoc, &statusErr) || statusErr.StatusCode() != http.StatusBadRequest {
				t.Fatalf("ApplyClaudeCredentialMetadataDoc() error = %T %v, want HTTP 400", errApplyDoc, errApplyDoc)
			}
		})
	}
}

func TestApplyClaudeCredentialMetadataRequiresAccountUUID(t *testing.T) {
	auth := &cliproxyauth.Auth{Metadata: map[string]any{
		claudeauth.ClaudeDeviceIDsMetadataKey: []string{
			"0000000000000000000000000000000000000000000000000000000000000000",
		},
	}}
	_, _, errApply := ApplyClaudeCredentialMetadata(
		[]byte(`{"messages":[]}`),
		auth,
		"11111111-2222-4333-8444-555555555555",
	)
	if errApply == nil {
		t.Fatal("ApplyClaudeCredentialMetadata() error = nil, want missing account UUID rejection")
	}
	var requestErr cliproxyexecutor.RequestScopedError
	if errors.As(errApply, &requestErr) && requestErr != nil && requestErr.IsRequestScoped() {
		t.Fatalf("missing credential identity error = %T %v, want credential-scoped", errApply, errApply)
	}
}

func TestApplyClaudeCredentialMetadataDocMutatesInPlace(t *testing.T) {
	auth := &cliproxyauth.Auth{Metadata: map[string]any{
		"account_uuid": "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		claudeauth.ClaudeDeviceIDsMetadataKey: []string{
			"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		},
	}}
	doc := ojson.NewDoc([]byte(`{"model":"claude-sonnet-4-5","messages":[]}`))
	deviceID, errApply := ApplyClaudeCredentialMetadataDoc(doc, auth, "11111111-2222-4333-8444-555555555555")
	if errApply != nil {
		t.Fatalf("ApplyClaudeCredentialMetadataDoc() error = %v", errApply)
	}
	if deviceID == "" {
		t.Fatal("expected non-empty deviceID")
	}
	out := doc.Bytes()
	if got := ojson.GetBytesNoCopy(out, "model").String(); got != "claude-sonnet-4-5" {
		t.Fatalf("model = %q, want claude-sonnet-4-5", got)
	}
	if !strings.Contains(ojson.GetBytesNoCopy(out, "metadata.user_id").String(), "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee") {
		t.Fatalf("metadata.user_id missing account_uuid: %s", out)
	}

	t.Run("empty base doc after SetRaw succeeds", func(t *testing.T) {
		emptyDoc := ojson.NewDoc(nil)
		if errSet := emptyDoc.SetRaw("messages", "[]"); errSet != nil {
			t.Fatalf("SetRaw(messages): %v", errSet)
		}
		if _, errApply := ApplyClaudeCredentialMetadataDoc(emptyDoc, auth, "11111111-2222-4333-8444-555555555555"); errApply != nil {
			t.Fatalf("ApplyClaudeCredentialMetadataDoc() error = %v", errApply)
		}
		emptyOut := emptyDoc.Bytes()
		if !strings.Contains(ojson.GetBytesNoCopy(emptyOut, "metadata.user_id").String(), "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee") {
			t.Fatalf("metadata.user_id missing account_uuid: %s", emptyOut)
		}
	})

	t.Run("deleted duplicate metadata on split tree succeeds", func(t *testing.T) {
		dedupDoc := ojson.NewDoc([]byte(`{"metadata":{"user_id":"{\"extra\":\"a\"}"},"metadata":{"user_id":"{\"extra\":\"b\"}"}}`))
		if errSet := dedupDoc.Set("model", "claude-3"); errSet != nil {
			t.Fatalf("Set(model): %v", errSet)
		}
		if errDel := dedupDoc.Delete("metadata"); errDel != nil {
			t.Fatalf("Delete(metadata): %v", errDel)
		}
		if _, errApply := ApplyClaudeCredentialMetadataDoc(dedupDoc, auth, "11111111-2222-4333-8444-555555555555"); errApply != nil {
			t.Fatalf("ApplyClaudeCredentialMetadataDoc() error = %v", errApply)
		}
		dedupOut := dedupDoc.Bytes()
		userID := ojson.GetBytesNoCopy(dedupOut, "metadata.user_id").String()
		if got := ojson.Get(userID, "extra").String(); got != "b" {
			t.Fatalf("metadata.user_id extra = %q, want b (from remaining metadata): %s", got, dedupOut)
		}
	})

	t.Run("remaining duplicate metadata on split tree fails", func(t *testing.T) {
		dupDoc := ojson.NewDoc([]byte(`{"metadata":{"user_id":"a"},"metadata":{"user_id":"b"}}`))
		if errSet := dupDoc.Set("model", "claude-3"); errSet != nil {
			t.Fatalf("Set(model): %v", errSet)
		}
		_, errApply := ApplyClaudeCredentialMetadataDoc(dupDoc, auth, "11111111-2222-4333-8444-555555555555")
		if errApply == nil {
			t.Fatal("ApplyClaudeCredentialMetadataDoc() error = nil, want duplicate metadata rejection")
		}
		var requestErr cliproxyexecutor.RequestScopedError
		if !errors.As(errApply, &requestErr) || requestErr == nil || !requestErr.IsRequestScoped() {
			t.Fatalf("ApplyClaudeCredentialMetadataDoc() error = %T %v, want request-scoped", errApply, errApply)
		}
	})

	t.Run("truncated tail values on split tree return request error without panic", func(t *testing.T) {
		truncatedBodies := []string{
			"{\"model\":\"claude\",\"metadata\":{},\"bad\":\"\\",
			"{\"model\":\"claude\",\"metadata\":{},\"bad\":{\"x\":\"\\",
			"{\"model\":\"claude\",\"metadata\":{},\"bad\":[1,2",
		}
		for _, body := range truncatedBodies {
			truncDoc := ojson.NewDoc([]byte(body))
			_ = truncDoc.Set("model", "claude-3")
			_, errApply := ApplyClaudeCredentialMetadataDoc(truncDoc, auth, "11111111-2222-4333-8444-555555555555")
			if errApply == nil {
				t.Fatalf("ApplyClaudeCredentialMetadataDoc(%q) error = nil, want invalid JSON rejection", body)
			}
			var requestErr cliproxyexecutor.RequestScopedError
			if !errors.As(errApply, &requestErr) || requestErr == nil || !requestErr.IsRequestScoped() {
				t.Fatalf("ApplyClaudeCredentialMetadataDoc(%q) error = %T %v, want request-scoped", body, errApply, errApply)
			}
		}
	})
}
