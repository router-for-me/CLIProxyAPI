package config

import "testing"

func TestAccessUsersLoadFromV8Layout(t *testing.T) {
	cfg, err := ParseConfigBytes([]byte(`config-version: 8
access:
  api-keys:
    - "plain-key"
  users:
    - name: alice
      api-keys: ["alice-key"]
    - name: bob
      api-keys: ["bob-key"]
      allow-shared: true
`))
	if err != nil {
		t.Fatalf("ParseConfigBytes() error = %v", err)
	}
	if len(cfg.APIKeys) != 1 || cfg.APIKeys[0] != "plain-key" {
		t.Fatalf("APIKeys = %v", cfg.APIKeys)
	}
	if len(cfg.AccessUsers) != 2 {
		t.Fatalf("AccessUsers = %#v, want 2 users", cfg.AccessUsers)
	}
	alice, bob := cfg.AccessUsers[0], cfg.AccessUsers[1]
	if alice.Name != "alice" || len(alice.APIKeys) != 1 || alice.APIKeys[0] != "alice-key" || alice.AllowShared {
		t.Fatalf("alice = %#v", alice)
	}
	if bob.Name != "bob" || !bob.AllowShared {
		t.Fatalf("bob = %#v", bob)
	}
	if err = ValidateV8Config([]byte("config-version: 8\naccess:\n  users:\n    - name: alice\n      api-keys: [\"k\"]\n")); err != nil {
		t.Fatalf("ValidateV8Config() error = %v", err)
	}
}
