package helps

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	homekv "github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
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

// A credential whose account profile could not be fetched has no account UUID.
// Its requests then keep the identity the caller sent instead of being rejected.
func TestApplyClaudeCredentialMetadataWithoutAccountUUIDPreservesPayload(t *testing.T) {
	auth := &cliproxyauth.Auth{Metadata: map[string]any{
		claudeauth.ClaudeDeviceIDsMetadataKey: []string{
			"0000000000000000000000000000000000000000000000000000000000000000",
		},
	}}
	payloads := [][]byte{
		[]byte(`{"messages":[]}`),
		[]byte(`{"messages":[],"metadata":{"user_id":"user_caller_account_session"}}`),
	}
	for _, payload := range payloads {
		updated, deviceID, errApply := ApplyClaudeCredentialMetadata(
			payload,
			auth,
			"11111111-2222-4333-8444-555555555555",
		)
		if errApply != nil {
			t.Fatalf("ApplyClaudeCredentialMetadata(%s) error = %v, want the caller's identity kept", payload, errApply)
		}
		if !bytes.Equal(updated, payload) {
			t.Fatalf("payload changed without account identity:\n got %s\nwant %s", updated, payload)
		}
		if deviceID == "" {
			t.Fatal("selected credential device = empty, want retained device selection")
		}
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

func TestClaudeDatePinSessionIDForUnconfirmedClaudeSessionSignals(t *testing.T) {
	const (
		sess1 = "11111111-2222-4333-8444-555555555551"
		sess2 = "11111111-2222-4333-8444-555555555552"
	)
	turn1A := []byte(`{"model":"claude-opus-5-6","system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.354.abc; cc_entrypoint=t3-code; cch=11111;"}],"messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>shared preamble</system-reminder>"},{"type":"text","text":"marker 1"}]},{"role":"system","content":[{"type":"text","text":"shared mid system"}]}]}`)
	turn2ToolOnly := []byte(`{"model":"claude-opus-5-6","system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.354.abc; cc_entrypoint=t3-code; cch=22222;"}],"messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>shared preamble</system-reminder>"},{"type":"text","text":"marker 1"}]},{"role":"system","content":[{"type":"text","text":"shared mid system"}]},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Read","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}]}`)
	turn3WithText := []byte(`{"model":"claude-opus-5-6","system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.354.abc; cc_entrypoint=t3-code; cch=33333;"}],"messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>shared preamble</system-reminder>"},{"type":"text","text":"marker 1"}]},{"role":"system","content":[{"type":"text","text":"shared mid system"}]},{"role":"assistant","content":[{"type":"text","text":"Reading file"},{"type":"tool_use","id":"toolu_1","name":"Read","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}]}`)

	callerA := map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-a"}
	callerB := map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-b"}

	// Same X-Claude-Code-Session-Id stays identical across turns (including after first
	// assistant text and per-request cch changes) and normalizes UUID letter case.
	h1 := http.Header{"X-Claude-Code-Session-Id": {sess1}}
	h1Upper := http.Header{"X-Claude-Code-Session-Id": {strings.ToUpper(sess1)}}
	key1 := ClaudeDatePinSessionIDForRequest(h1, turn1A, turn1A, false, callerA)
	key2 := ClaudeDatePinSessionIDForRequest(h1, turn2ToolOnly, turn2ToolOnly, false, callerA)
	key3 := ClaudeDatePinSessionIDForRequest(h1, turn3WithText, turn3WithText, false, callerA)
	keyUpper := ClaudeDatePinSessionIDForRequest(h1Upper, turn1A, turn1A, false, callerA)
	if key1 == "" || key1 == sess1 {
		t.Fatalf("unconfirmed date-pin key = %q, want non-empty scoped key distinct from raw UUID %q", key1, sess1)
	}
	if key2 != key1 || key3 != key1 || keyUpper != key1 {
		t.Fatalf("date-pin key drifted across turns/case: turn1=%q turn2=%q turn3=%q upper=%q", key1, key2, key3, keyUpper)
	}

	// Distinct conversations sharing the exact same opening preamble get distinct keys.
	h2 := http.Header{"X-Claude-Code-Session-Id": {sess2}}
	keySess2 := ClaudeDatePinSessionIDForRequest(h2, turn1A, turn1A, false, callerA)
	if keySess2 == "" || keySess2 == key1 {
		t.Fatalf("distinct session UUID collided with sess1: sess1=%q sess2=%q", key1, keySess2)
	}

	// Two authenticated downstream callers sending the same UUID must be isolated,
	// both via CallerScopeMetadataKey and via APIKeyFromContext fallback.
	keyCallerB := ClaudeDatePinSessionIDForRequest(h1, turn1A, turn1A, false, callerB)
	if keyCallerB == "" || keyCallerB == key1 {
		t.Fatalf("caller B collided with caller A for same UUID: A=%q B=%q", key1, keyCallerB)
	}
	gin.SetMode(gin.TestMode)
	ginCtxA, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginCtxA.Set("userApiKey", "sk-proxy-caller-a")
	ctxKeyA := context.WithValue(context.Background(), "gin", ginCtxA)
	ginCtxB, _ := gin.CreateTestContext(httptest.NewRecorder())
	ginCtxB.Set("userApiKey", "sk-proxy-caller-b")
	ctxKeyB := context.WithValue(context.Background(), "gin", ginCtxB)
	ctxPinA := ClaudeDatePinSessionIDForRequestWithContext(ctxKeyA, h1, turn1A, turn1A, false)
	ctxPinB := ClaudeDatePinSessionIDForRequestWithContext(ctxKeyB, h1, turn1A, turn1A, false)
	metaPinA := ClaudeDatePinSessionIDForRequest(h1, turn1A, turn1A, false, map[string]any{
		cliproxyexecutor.CallerScopeMetadataKey: cliproxysession.CallerScope("sk-proxy-caller-a"),
	})
	if ctxPinA == "" || ctxPinB == "" || ctxPinA == ctxPinB {
		t.Fatalf("context API key isolation failed: A=%q B=%q", ctxPinA, ctxPinB)
	}
	if ctxPinA != metaPinA {
		t.Fatalf("context API key scope = %q, want CallerScopeMetadataKey parity %q", ctxPinA, metaPinA)
	}

	// Malformed header falls back to valid metadata.user_id JSON and legacy session UUIDs.
	jsonMetaPayload := []byte(`{"model":"claude-opus-5-6","messages":[{"role":"user","content":"hi"}],"metadata":{"user_id":"{\"session_id\":\"` + sess1 + `\"}"}}`)
	legacyMetaPayload := []byte(`{"model":"claude-opus-5-6","messages":[{"role":"user","content":"hi"}],"metadata":{"user_id":"user_abcdef_account__session_` + sess1 + `"}}`)
	badHeader := http.Header{"X-Claude-Code-Session-Id": {"not-a-valid-uuid"}}
	if got := ClaudeDatePinSessionIDForRequest(badHeader, jsonMetaPayload, jsonMetaPayload, false, callerA); got != key1 {
		t.Fatalf("malformed header + JSON metadata.user_id key = %q, want %q", got, key1)
	}
	if got := ClaudeDatePinSessionIDForRequest(nil, legacyMetaPayload, legacyMetaPayload, false, callerA); got != key1 {
		t.Fatalf("legacy metadata.user_id key = %q, want %q", got, key1)
	}

	// Subagent header and top-level metadata agent/subagent fields isolate subagent
	// date pins from the root session and from each other, while explicit "main"
	// matches an omitted agent ID just like session.ExtractSessionInfo.
	subagentHeaders := http.Header{
		"X-Claude-Code-Session-Id": {sess1},
		"X-Claude-Code-Agent-Id":   {"agent-worker-1"},
	}
	keySubagent := ClaudeDatePinSessionIDForRequest(subagentHeaders, turn1A, turn1A, false, callerA)
	if keySubagent == "" || keySubagent == key1 {
		t.Fatalf("subagent date-pin key = %q, must differ from main session %q", keySubagent, key1)
	}
	topMetaAgentA := []byte(`{"model":"claude-opus-5-6","messages":[{"role":"user","content":"hi"}],"metadata":{"user_id":"{\"session_id\":\"` + sess1 + `\"}","agent_id":"worker-a"}}`)
	topMetaAgentB := []byte(`{"model":"claude-opus-5-6","messages":[{"role":"user","content":"hi"}],"metadata":{"user_id":"{\"session_id\":\"` + sess1 + `\"}","agent_id":"worker-b"}}`)
	topMetaSubagentA := []byte(`{"model":"claude-opus-5-6","messages":[{"role":"user","content":"hi"}],"metadata":{"user_id":"{\"session_id\":\"` + sess1 + `\"}","subagent_id":"sub-a"}}`)
	nestedMetaAgentA := []byte(`{"request":{"metadata":{"agent_id":"worker-a"}}}`)
	keyMetaAgentA := ClaudeDatePinSessionIDForRequest(h1, topMetaAgentA, topMetaAgentA, false, callerA)
	keyMetaAgentB := ClaudeDatePinSessionIDForRequest(h1, topMetaAgentB, topMetaAgentB, false, callerA)
	keyMetaSubagentA := ClaudeDatePinSessionIDForRequest(h1, topMetaSubagentA, topMetaSubagentA, false, callerA)
	keyNestedAgentA := ClaudeDatePinSessionIDForRequest(h1, nestedMetaAgentA, nestedMetaAgentA, false, callerA)
	if keyMetaAgentA == "" || keyMetaAgentA == key1 || keyMetaAgentB == "" || keyMetaAgentB == key1 || keyMetaAgentA == keyMetaAgentB {
		t.Fatalf("top-level metadata.agent_id isolation failed: root=%q agentA=%q agentB=%q", key1, keyMetaAgentA, keyMetaAgentB)
	}
	if keyMetaSubagentA == "" || keyMetaSubagentA == key1 || keyMetaSubagentA == keyMetaAgentA {
		t.Fatalf("top-level metadata.subagent_id isolation failed: root=%q agentA=%q subA=%q", key1, keyMetaAgentA, keyMetaSubagentA)
	}
	if keyNestedAgentA != keyMetaAgentA {
		t.Fatalf("nested request.metadata.agent_id = %q, want parity with top-level %q", keyNestedAgentA, keyMetaAgentA)
	}
	// Same top-level metadata.agent_id isolation holds when falling back to metadata.user_id.
	if gotFallbackAgentA := ClaudeDatePinSessionIDForRequest(badHeader, topMetaAgentA, topMetaAgentA, false, callerA); gotFallbackAgentA != keyMetaAgentA {
		t.Fatalf("metadata.user_id fallback with top-level metadata.agent_id = %q, want %q", gotFallbackAgentA, keyMetaAgentA)
	}
	// Explicit "main" agent ID in header or metadata equals omitted root agent ID.
	mainHeader := http.Header{
		"X-Claude-Code-Session-Id": {sess1},
		"X-Claude-Code-Agent-Id":   {"main"},
	}
	mainTopMeta := []byte(`{"model":"claude-opus-5-6","messages":[{"role":"user","content":"hi"}],"metadata":{"user_id":"{\"session_id\":\"` + sess1 + `\"}","agent_id":"main"}}`)
	mainUserIDMeta := []byte(`{"model":"claude-opus-5-6","messages":[{"role":"user","content":"hi"}],"metadata":{"user_id":"{\"session_id\":\"` + sess1 + `\",\"agent_id\":\"main\"}"}}`)
	if got := ClaudeDatePinSessionIDForRequest(mainHeader, topMetaAgentA, topMetaAgentA, false, callerA); got != key1 {
		t.Fatalf("explicit X-Claude-Code-Agent-Id=main key = %q, want root key %q", got, key1)
	}
	if got := ClaudeDatePinSessionIDForRequest(h1, mainTopMeta, mainTopMeta, false, callerA); got != key1 {
		t.Fatalf("explicit metadata.agent_id=main key = %q, want root key %q", got, key1)
	}
	if got := ClaudeDatePinSessionIDForRequest(nil, mainUserIDMeta, mainUserIDMeta, false, callerA); got != key1 {
		t.Fatalf("explicit metadata.user_id.agent_id=main key = %q, want root key %q", got, key1)
	}

	// Rotating X-Client-Request-Id must not override a valid X-Claude-Code-Session-Id.
	withClientReq1 := http.Header{"X-Claude-Code-Session-Id": {sess1}, "X-Client-Request-Id": {"req-1"}}
	withClientReq2 := http.Header{"X-Claude-Code-Session-Id": {sess1}, "X-Client-Request-Id": {"req-2"}}
	if got1, got2 := ClaudeDatePinSessionIDForRequest(withClientReq1, turn1A, turn1A, false, callerA), ClaudeDatePinSessionIDForRequest(withClientReq2, turn3WithText, turn3WithText, false, callerA); got1 != key1 || got2 != key1 {
		t.Fatalf("X-Client-Request-Id overrode X-Claude-Code-Session-Id: got (%q, %q), want %q", got1, got2, key1)
	}

	// Stronger explicit non-Claude session headers keep precedence.
	withExplicitHeader := http.Header{
		"X-Session-ID":             {"explicit-proxy-session"},
		"X-Claude-Code-Session-Id": {sess1},
	}
	wantExplicit := ClaudeDatePinSessionIDForRequest(http.Header{"X-Session-ID": {"explicit-proxy-session"}}, turn1A, turn1A, false, callerA)
	if got := ClaudeDatePinSessionIDForRequest(withExplicitHeader, turn1A, turn1A, false, callerA); got != wantExplicit {
		t.Fatalf("X-Session-ID precedence broken: got %q, want %q", got, wantExplicit)
	}

	// Confirmed native Claude Code callers keep the bare native UUID unchanged.
	if got := ClaudeDatePinSessionIDForRequest(h1, turn1A, turn1A, true, callerA); got != sess1 {
		t.Fatalf("confirmed native caller key = %q, want bare %q", got, sess1)
	}
}
