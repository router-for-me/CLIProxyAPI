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

	// Date-pin session key preserves legacy primary identity + SHA-1 derivation
	// for upgrade compatibility (both explicit headers and multi-turn fullHash keys).
	const headerSess = "legacy-upgrade-session"
	wantLegacyKey := uuid.NewSHA1(uuid.NameSpaceOID, []byte("cli-proxy-api\x00claude\x00agent-conversation\x00header:"+headerSess)).String()
	gotDatePinKey := ClaudeDatePinSessionIDForRequest(http.Header{"X-Session-ID": {headerSess}}, turn1, turn1, false)
	if gotDatePinKey != wantLegacyKey {
		t.Fatalf("ClaudeDatePinSessionIDForRequest() = %q, want legacy key %q", gotDatePinKey, wantLegacyKey)
	}
	legacyTurn2Identity := cliproxyauth.ExtractSessionID(nil, turn2, nil)
	wantLegacyTurn2Key := uuid.NewSHA1(uuid.NameSpaceOID, []byte("cli-proxy-api\x00claude\x00agent-conversation\x00"+legacyTurn2Identity)).String()
	gotTurn2DatePinKey := ClaudeDatePinSessionIDForRequest(nil, turn2, turn2, false)
	if gotTurn2DatePinKey != wantLegacyTurn2Key {
		t.Fatalf("ClaudeDatePinSessionIDForRequest(turn2) = %q, want legacy fullHash key %q", gotTurn2DatePinKey, wantLegacyTurn2Key)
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

func TestApplyClaudeCredentialMetadataFiltersUnmeasuredIdentityKeys(t *testing.T) {
	deviceID := "0000000000000000000000000000000000000000000000000000000000000000"
	auth := &cliproxyauth.Auth{Metadata: map[string]any{
		"account_uuid":                        "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		claudeauth.ClaudeDeviceIDsMetadataKey: []string{deviceID},
	}}
	body := []byte(`{"messages":[{"role":"user","content":"x"}],"metadata":{"user_id":"{\"device_id\":\"downstream-device\",\"account_uuid\":\"downstream-account\",\"session_id\":\"downstream-session\",\"parent_session_id\":\"parent-1\",\"cc_entrypoint\":\"cli\",\"extra\":true}"}}`)

	updated, _, errApply := ApplyClaudeCredentialMetadata(body, auth, "11111111-2222-4333-8444-555555555555")
	if errApply != nil {
		t.Fatalf("ApplyClaudeCredentialMetadata() error = %v", errApply)
	}
	userID := ojson.GetBytes(updated, "metadata.user_id").String()
	if got := ojson.Get(userID, "parent_session_id").String(); got != "parent-1" {
		t.Errorf("parent_session_id = %q, want preserved", got)
	}
	for _, key := range []string{"cc_entrypoint", "extra"} {
		if ojson.Get(userID, key).Exists() {
			t.Errorf("metadata.user_id unexpectedly preserved %s: %s", key, userID)
		}
	}
}

func TestApplyClaudeCredentialMetadataUsesCredentialDeviceAndPreservesAllowedExtras(t *testing.T) {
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
	if ojson.Get(userID, "extra").Exists() {
		t.Fatal("unmeasured extra metadata was preserved")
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
		if ojson.Get(userID, "extra").Exists() {
			t.Fatalf("metadata.user_id preserved unmeasured extra: %s", dedupOut)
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

// ClaudeAuthKind must classify exactly like Auth.AuthKind; it only changes how
// the metadata is read.
func TestClaudeAuthKindMatchesAuthKind(t *testing.T) {
	for _, tc := range []struct {
		name string
		auth *cliproxyauth.Auth
	}{
		{"nil auth", nil},
		{"empty", &cliproxyauth.Auth{}},
		{"auth_kind attribute", &cliproxyauth.Auth{Attributes: map[string]string{"auth_kind": "oauth"}, Metadata: map[string]any{"auth_kind": "api_key"}}},
		{"auth_kind metadata", &cliproxyauth.Auth{Metadata: map[string]any{"auth_kind": "api-key"}}},
		{"api_key attribute", &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "sk-ant-api03-x"}}},
		{"api_key attribute with oauth metadata", &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "sk-ant-api03-x"}, Metadata: map[string]any{"access_token": "sk-ant-oat-x"}}},
		{"oauth token metadata", &cliproxyauth.Auth{Metadata: map[string]any{"access_token": "sk-ant-oat-x"}}},
		{"nested token metadata", &cliproxyauth.Auth{Metadata: map[string]any{"token": map[string]any{"access_token": "x"}}}},
		{"use_siwc metadata", &cliproxyauth.Auth{Metadata: map[string]any{"use_siwc": true}}},
		{"non-string auth_kind", &cliproxyauth.Auth{Metadata: map[string]any{"auth_kind": 1}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, want := ClaudeAuthKind(tc.auth), tc.auth.AuthKind(); got != want {
				t.Fatalf("ClaudeAuthKind() = %q, want AuthKind() %q", got, want)
			}
		})
	}
}

func TestClaudeDatePinSessionIDIsolatesOpenCodeChildSessions(t *testing.T) {
	payload := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":"hello"}]}`)
	auth := &cliproxyauth.Auth{ID: "cred-opencode-test"}

	parentHeaders := http.Header{
		"X-Session-Id": {"ses_parent_001"},
	}
	parentWithMatchingHeader := http.Header{
		"X-Session-Id":          {"ses_parent_001"},
		"x-opencode-session-id": {"ses_parent_001"},
	}
	child1Headers := http.Header{
		"X-Session-Id":          {"ses_parent_001"},
		"x-opencode-session-id": {"ses_child_001"},
	}
	child1CanonicalHeaders := http.Header{
		"X-Session-Id":          {"ses_parent_001"},
		"X-Opencode-Session-Id": {"ses_child_001"},
	}
	child2Headers := http.Header{
		"X-Session-Id":          {"ses_parent_001"},
		"x-opencode-session-id": {"ses_child_002"},
	}

	parentPinID := ClaudeDatePinSessionIDForRequest(parentHeaders, payload, payload, false)
	parentMatchingPinID := ClaudeDatePinSessionIDForRequest(parentWithMatchingHeader, payload, payload, false)
	child1PinID := ClaudeDatePinSessionIDForRequest(child1Headers, payload, payload, false)
	child1CanonicalPinID := ClaudeDatePinSessionIDForRequest(child1CanonicalHeaders, payload, payload, false)
	child2PinID := ClaudeDatePinSessionIDForRequest(child2Headers, payload, payload, false)

	if parentPinID == "" {
		t.Fatal("parent date-pin session ID is empty")
	}
	if parentMatchingPinID != parentPinID {
		t.Fatalf("matching x-opencode-session-id changed parent key: got %q, want %q", parentMatchingPinID, parentPinID)
	}
	if child1PinID == "" || child1PinID == parentPinID {
		t.Fatalf("child 1 date-pin session ID = %q, must differ from parent %q", child1PinID, parentPinID)
	}
	if child1CanonicalPinID != child1PinID {
		t.Fatalf("canonical header key produced %q, want %q", child1CanonicalPinID, child1PinID)
	}
	if child2PinID == "" || child2PinID == parentPinID || child2PinID == child1PinID {
		t.Fatalf("child 2 date-pin session ID = %q, must differ from parent %q and child 1 %q", child2PinID, parentPinID, child1PinID)
	}

	// Resuming a child session directly as a root session keeps the same date-pin key.
	resumedChild1PinID := ClaudeDatePinSessionIDForRequest(http.Header{"X-Session-Id": {"ses_child_001"}}, payload, payload, false)
	if resumedChild1PinID != child1PinID {
		t.Fatalf("resumed child 1 date-pin key = %q, want %q", resumedChild1PinID, child1PinID)
	}

	// Routing affinity and outbound session UUID must stay anchored to X-Session-Id.
	if gotAffinity := cliproxyauth.ExtractSessionID(child1Headers, payload, nil); gotAffinity != "header:ses_parent_001" {
		t.Fatalf("ExtractSessionID(child1) = %q, want parent affinity header:ses_parent_001", gotAffinity)
	}
	parentOutbound := ClaudeAgentSessionUUIDForRequestWithCredential(parentHeaders, payload, payload, false, auth, "token-1")
	child1Outbound := ClaudeAgentSessionUUIDForRequestWithCredential(child1Headers, payload, payload, false, auth, "token-1")
	if child1Outbound != parentOutbound {
		t.Fatalf("child 1 outbound session UUID = %q, want unchanged parent UUID %q", child1Outbound, parentOutbound)
	}

	// Invalid x-opencode-session-id values must fall back to the legacy X-Session-Id key.
	for _, bad := range []string{"", "   ", "bad\nvalue", strings.Repeat("a", 257)} {
		badHeaders := http.Header{
			"X-Session-Id":          {"ses_parent_001"},
			"x-opencode-session-id": {bad},
		}
		if got := ClaudeDatePinSessionIDForRequest(badHeaders, payload, payload, false); got != parentPinID {
			t.Fatalf("invalid x-opencode-session-id (%q) = %q, want fallback parent key %q", bad, got, parentPinID)
		}
	}

	// Confirmed native Claude Code callers ignore x-opencode-session-id.
	const nativeUUID = "11111111-2222-4333-8444-555555555555"
	nativeHeaders := http.Header{
		"X-Claude-Code-Session-Id": {nativeUUID},
		"x-opencode-session-id":    {"ses_child_001"},
	}
	if got := ClaudeDatePinSessionIDForRequest(nativeHeaders, payload, payload, true); got != nativeUUID {
		t.Fatalf("confirmed native caller date-pin key = %q, want native UUID %q", got, nativeUUID)
	}

	// X-Session-Affinity matching preserves legacy affinity key; distinct child gets its own key.
	affinityParentPin := ClaudeDatePinSessionIDForRequest(http.Header{"X-Session-Affinity": {"ses_aff_parent"}}, payload, payload, false)
	affinitySamePin := ClaudeDatePinSessionIDForRequest(http.Header{
		"X-Session-Affinity":    {"ses_aff_parent"},
		"x-opencode-session-id": {"ses_aff_parent"},
	}, payload, payload, false)
	affinityChildPin := ClaudeDatePinSessionIDForRequest(http.Header{
		"X-Session-Affinity":    {"ses_aff_parent"},
		"x-opencode-session-id": {"ses_aff_child"},
	}, payload, payload, false)
	if affinitySamePin != affinityParentPin {
		t.Fatalf("matching X-Session-Affinity key = %q, want legacy %q", affinitySamePin, affinityParentPin)
	}
	if affinityChildPin == "" || affinityChildPin == affinityParentPin {
		t.Fatalf("distinct x-opencode-session-id with X-Session-Affinity = %q, must differ from %q", affinityChildPin, affinityParentPin)
	}
	// Resuming an X-Session-Affinity child directly as a root session keeps the same affinity-prefixed date-pin key.
	affinityResumedChildPin := ClaudeDatePinSessionIDForRequest(http.Header{
		"X-Session-Affinity":    {"ses_aff_child"},
		"x-opencode-session-id": {"ses_aff_child"},
	}, payload, payload, false)
	if affinityResumedChildPin != affinityChildPin {
		t.Fatalf("resumed X-Session-Affinity child date-pin key = %q, want %q", affinityResumedChildPin, affinityChildPin)
	}

	// Standalone x-opencode-session-id without X-Session-Id produces a stable key.
	soloPin := ClaudeDatePinSessionIDForRequest(http.Header{"x-opencode-session-id": {"ses_solo_001"}}, payload, payload, false)
	if soloPin == "" || soloPin == parentPinID {
		t.Fatalf("standalone x-opencode-session-id key = %q, want distinct non-empty key", soloPin)
	}
}
