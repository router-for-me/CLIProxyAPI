package auth

import (
	"context"
	"testing"
	"time"

	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type fakeGinGetter map[string]any

func (f fakeGinGetter) Get(key string) (any, bool) {
	value, ok := f[key]
	return value, ok
}

func ownedAuth(id, owner string) *Auth {
	auth := &Auth{ID: id, Provider: "codex", Metadata: map[string]any{}}
	if owner != "" {
		auth.Metadata[MetadataKeyOwner] = owner
	}
	ApplyAuthOwnerMetadata(auth)
	return auth
}

func TestCredentialOwnerScopeAllows(t *testing.T) {
	alice := ownedAuth("alice", "alice")
	shared := ownedAuth("shared", "")
	cases := []struct {
		name   string
		scope  CredentialOwnerScope
		auth   *Auth
		allows bool
	}{
		{"owner uses own", CredentialOwnerScope{User: "alice"}, alice, true},
		{"owner match ignores case", CredentialOwnerScope{User: "Alice"}, alice, true},
		{"other user blocked", CredentialOwnerScope{User: "bob", AllowShared: true}, alice, false},
		{"unscoped request blocked from owned", CredentialOwnerScope{}, alice, false},
		{"unscoped request uses shared", CredentialOwnerScope{}, shared, true},
		{"user without allow-shared blocked from shared", CredentialOwnerScope{User: "bob"}, shared, false},
		{"user with allow-shared uses shared", CredentialOwnerScope{User: "bob", AllowShared: true}, shared, true},
	}
	for _, tc := range cases {
		if got := tc.scope.Allows(tc.auth); got != tc.allows {
			t.Errorf("%s: Allows() = %v, want %v", tc.name, got, tc.allows)
		}
	}
}

func TestApplyAuthOwnerMetadataRejectsUnsafeOwner(t *testing.T) {
	auth := ownedAuth("x", "../evil")
	if owner := AuthOwner(auth); owner != "" {
		t.Fatalf("AuthOwner() = %q, want empty", owner)
	}
}

func TestCredentialOwnerScopeFromGinAccessMetadata(t *testing.T) {
	ctx := context.WithValue(context.Background(), "gin", fakeGinGetter{
		"accessMetadata": map[string]string{sdkaccess.MetadataKeyUser: "alice", sdkaccess.MetadataKeyAllowShared: "true"},
	})
	scope := CredentialOwnerScopeFromContext(ctx)
	if scope.User != "alice" || !scope.AllowShared {
		t.Fatalf("scope = %#v, want alice with shared", scope)
	}
}

func TestManagerSelectionRespectsCredentialOwner(t *testing.T) {
	manager := NewManager(nil, &RoundRobinSelector{}, nil)
	manager.executors["codex"] = schedulerTestExecutor{}
	for _, candidate := range []*Auth{ownedAuth("alice-codex", "alice"), ownedAuth("bob-codex", "bob"), ownedAuth("shared-codex", "")} {
		if _, errRegister := manager.Register(context.Background(), candidate); errRegister != nil {
			t.Fatalf("Register(%s) error = %v", candidate.ID, errRegister)
		}
	}

	pickAll := func(ctx context.Context) map[string]bool {
		seen := make(map[string]bool)
		for i := 0; i < 6; i++ {
			for _, pick := range []func() (*Auth, error){
				func() (*Auth, error) {
					auth, _, err := manager.pickNext(ctx, "codex", "", cliproxyexecutor.Options{}, nil)
					return auth, err
				},
				func() (*Auth, error) {
					auth, _, err := manager.pickNextLegacy(ctx, "codex", "", cliproxyexecutor.Options{}, nil)
					return auth, err
				},
			} {
				auth, err := pick()
				if err != nil {
					continue
				}
				seen[auth.ID] = true
			}
		}
		return seen
	}

	alice := pickAll(WithCredentialOwnerScope(context.Background(), CredentialOwnerScope{User: "alice"}))
	if len(alice) != 1 || !alice["alice-codex"] {
		t.Fatalf("alice picked %v, want only alice-codex", alice)
	}
	aliceShared := pickAll(WithCredentialOwnerScope(context.Background(), CredentialOwnerScope{User: "alice", AllowShared: true}))
	if len(aliceShared) != 2 || !aliceShared["alice-codex"] || !aliceShared["shared-codex"] {
		t.Fatalf("alice+shared picked %v, want alice-codex and shared-codex", aliceShared)
	}
	anonymous := pickAll(context.Background())
	if len(anonymous) != 1 || !anonymous["shared-codex"] {
		t.Fatalf("plain key picked %v, want only shared-codex", anonymous)
	}
	carol := pickAll(WithCredentialOwnerScope(context.Background(), CredentialOwnerScope{User: "carol"}))
	if len(carol) != 0 {
		t.Fatalf("carol picked %v, want nothing", carol)
	}
}

func TestHomeDispatchSelectionRespectsCredentialOwner(t *testing.T) {
	dispatcher := &fixtureHomeDispatcher{payload: []byte(`{"auth":{"id":"cred-1","provider":"codex","metadata":{"owner":"alice"}}}`)}
	manager := newHomeSelectionTestManager(t, dispatcher)
	manager.executors["codex"] = schedulerTestExecutor{provider: "codex"}

	bob := WithCredentialOwnerScope(context.Background(), CredentialOwnerScope{User: "bob", AllowShared: true})
	if selection, errPick := manager.pickHomeDispatchSelection(bob, "gpt", cliproxyexecutor.Options{}); selection != nil || errPick == nil {
		t.Fatalf("bob got alice's Home credential: selection=%#v error=%v", selection, errPick)
	}
	if freeze := manager.HomeDispatchBundle().registry.FreezeInFlight(time.Now()); len(freeze.Executions) != 0 {
		t.Fatalf("rejected selection was not released: %#v", freeze)
	}
	alice := WithCredentialOwnerScope(context.Background(), CredentialOwnerScope{User: "alice"})
	selection, errPick := manager.pickHomeDispatchSelection(alice, "gpt", cliproxyexecutor.Options{})
	if errPick != nil || selection == nil {
		t.Fatalf("alice: selection=%#v error=%v", selection, errPick)
	}
	selection.End("test")
}
