package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
	"golang.org/x/crypto/bcrypt"
)

const uploadTestPlaintextSecret = "upload-plaintext-secret"

func writeUploadTestConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if errWrite := os.WriteFile(path, []byte(content), 0o600); errWrite != nil {
		t.Fatalf("write config: %v", errWrite)
	}
	return path
}

func readUploadTestConfig(t *testing.T, path string) string {
	t.Helper()
	data, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatalf("read config: %v", errRead)
	}
	return string(data)
}

func uploadTestBcrypt(t *testing.T) string {
	t.Helper()
	hashed, errHash := bcrypt.GenerateFromPassword([]byte(uploadTestPlaintextSecret), bcrypt.MinCost)
	if errHash != nil {
		t.Fatalf("bcrypt.GenerateFromPassword() error = %v", errHash)
	}
	return string(hashed)
}

// uploadTestSecret returns the secret-key stored under section and whether it exists.
func uploadTestSecret(t *testing.T, data, section string) (string, bool) {
	t.Helper()
	var doc map[string]any
	if errParse := yaml.Unmarshal([]byte(data), &doc); errParse != nil {
		t.Fatalf("parse config: %v", errParse)
	}
	management, _ := doc[section].(map[string]any)
	secret, found := management["secret-key"].(string)
	return secret, found
}

func assertUploadTestHashed(t *testing.T, data, section string) {
	t.Helper()
	secret, _ := uploadTestSecret(t, data, section)
	if errCompare := bcrypt.CompareHashAndPassword([]byte(secret), []byte(uploadTestPlaintextSecret)); errCompare != nil {
		t.Fatalf("%s.secret-key %q is not the bcrypt hash of the plaintext secret:\n%s", section, secret, data)
	}
}

func TestPrepareConfigFileForUploadHashesPlaintextSecret(t *testing.T) {
	for _, tc := range []struct {
		name    string
		section string
		other   string
	}{
		{name: "legacy layout", section: "remote-management", other: "management"},
		{name: "v8 layout", section: "management", other: "remote-management"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeUploadTestConfig(t, "# operator note\nport: 8317\n"+tc.section+":\n  secret-key: "+uploadTestPlaintextSecret+"\n")

			if errPrepare := PrepareConfigFileForUpload(path); errPrepare != nil {
				t.Fatalf("PrepareConfigFileForUpload() error = %v", errPrepare)
			}

			saved := readUploadTestConfig(t, path)
			if strings.Contains(saved, uploadTestPlaintextSecret) {
				t.Fatalf("config still holds the plaintext secret:\n%s", saved)
			}
			if !strings.Contains(saved, "# operator note") || !strings.Contains(saved, "port: 8317") {
				t.Fatalf("hashing dropped unrelated content:\n%s", saved)
			}
			assertUploadTestHashed(t, saved, tc.section)
			if _, found := uploadTestSecret(t, saved, tc.other); found {
				t.Fatalf("hashing wrote a secret under %s:\n%s", tc.other, saved)
			}
		})
	}
}

// Keys only name settings, so a secret spelled like a key must not block the upload.
func TestPrepareConfigFileForUploadIgnoresKeysSpelledLikeSecret(t *testing.T) {
	hashed := uploadTestBcrypt(t)
	for _, tc := range []struct {
		name    string
		content string
		check   func(t *testing.T, saved string)
	}{
		{
			name:    "v8 secret spelled like its section",
			content: "management:\n  secret-key: management\n",
			check: func(t *testing.T, saved string) {
				secret, _ := uploadTestSecret(t, saved, "management")
				if errCompare := bcrypt.CompareHashAndPassword([]byte(secret), []byte("management")); errCompare != nil {
					t.Fatalf("management.secret-key %q is not the bcrypt hash of the secret:\n%s", secret, saved)
				}
			},
		},
		{
			name:    "overridden legacy secret spelled like the v8 section",
			content: "remote-management:\n  secret-key: management\nmanagement:\n  secret-key: '" + hashed + "'\n",
			check: func(t *testing.T, saved string) {
				if secret, _ := uploadTestSecret(t, saved, "management"); secret != hashed {
					t.Fatalf("management.secret-key = %q, want the existing hash kept:\n%s", secret, saved)
				}
				if _, found := uploadTestSecret(t, saved, "remote-management"); found {
					t.Fatalf("conflicting legacy secret kept:\n%s", saved)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeUploadTestConfig(t, tc.content)

			if errPrepare := PrepareConfigFileForUpload(path); errPrepare != nil {
				t.Fatalf("PrepareConfigFileForUpload() error = %v", errPrepare)
			}

			tc.check(t, readUploadTestConfig(t, path))
		})
	}
}

// A YAML null elsewhere is not the string secret "null", so it must not block the upload.
func TestPrepareConfigFileForUploadIgnoresYAMLNullBesideStringNullSecret(t *testing.T) {
	path := writeUploadTestConfig(t, "proxy-url: null\nmanagement:\n  secret-key: 'null'\n")

	if errPrepare := PrepareConfigFileForUpload(path); errPrepare != nil {
		t.Fatalf("PrepareConfigFileForUpload() error = %v", errPrepare)
	}

	saved := readUploadTestConfig(t, path)
	secret, _ := uploadTestSecret(t, saved, "management")
	if errCompare := bcrypt.CompareHashAndPassword([]byte(secret), []byte("null")); errCompare != nil {
		t.Fatalf("management.secret-key %q is not the bcrypt hash of the string secret:\n%s", secret, saved)
	}
}

// A partially migrated config can keep a legacy plaintext secret next to the v8 key.
// The startup load drops that conflicting legacy field, so it must not be uploaded.
func TestPrepareConfigFileForUploadDropsConflictingLegacySecret(t *testing.T) {
	hashed := uploadTestBcrypt(t)
	for _, tc := range []struct {
		name     string
		v8Secret string
	}{
		{name: "duplicated plaintext", v8Secret: uploadTestPlaintextSecret},
		{name: "stale legacy beside hashed v8", v8Secret: "'" + hashed + "'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeUploadTestConfig(t, "remote-management:\n  secret-key: "+uploadTestPlaintextSecret+"\nmanagement:\n  secret-key: "+tc.v8Secret+"\n")

			if errPrepare := PrepareConfigFileForUpload(path); errPrepare != nil {
				t.Fatalf("PrepareConfigFileForUpload() error = %v", errPrepare)
			}

			saved := readUploadTestConfig(t, path)
			if strings.Contains(saved, uploadTestPlaintextSecret) {
				t.Fatalf("config still holds the plaintext secret:\n%s", saved)
			}
			assertUploadTestHashed(t, saved, "management")
			if _, found := uploadTestSecret(t, saved, "remote-management"); found {
				t.Fatalf("conflicting legacy secret kept:\n%s", saved)
			}
		})
	}
}

func TestPrepareConfigFileForUploadLeavesSettledConfigUntouched(t *testing.T) {
	hashed := uploadTestBcrypt(t)
	shippedTemplate, errTemplate := os.ReadFile(filepath.Join("..", "..", "config.example.yaml"))
	if errTemplate != nil {
		t.Fatalf("read config.example.yaml: %v", errTemplate)
	}
	for name, content := range map[string]string{
		"hashed legacy secret": "# operator note\nremote-management:\n  secret-key: '" + hashed + "'\n",
		"hashed v8 secret":     "# operator note\nmanagement:\n  secret-key: '" + hashed + "'\n",
		"no secret":            "# operator note\nport: 8317\n",
		"null v8 secret":       "# operator note\nmanagement:\n  secret-key: null\n",
		"tilde legacy secret":  "# operator note\nremote-management:\n  secret-key: ~\n",
		"shipped template":     string(shippedTemplate),
	} {
		t.Run(name, func(t *testing.T) {
			settled, _, errEnsure := EnsureServerIDInConfigBytes([]byte(content))
			if errEnsure != nil {
				t.Fatal(errEnsure)
			}
			path := writeUploadTestConfig(t, string(settled))

			snapshot, errPrepare := PrepareConfigFileForUploadWithOptional(path, false)
			if errPrepare != nil {
				t.Fatalf("prepare config: %v", errPrepare)
			}
			if string(snapshot) != string(settled) || readUploadTestConfig(t, path) != string(settled) {
				t.Fatal("preparing an already settled config changed its bytes")
			}
		})
	}
}

// A config whose secret cannot be hashed into the file still holds the plaintext, so
// callers must hear about it and not upload the file.
func TestPrepareConfigFileForUploadReportsSecretItCannotHash(t *testing.T) {
	for _, tc := range []struct {
		name     string
		content  string
		readOnly bool
	}{
		{name: "unparsable", content: "remote-management:\n  secret-key: " + uploadTestPlaintextSecret + "\nport: [8317\n"},
		{name: "secret too long for bcrypt", content: "remote-management:\n  secret-key: " + strings.Repeat("s", 73) + "\n"},
		{name: "read-only file", content: "remote-management:\n  secret-key: " + uploadTestPlaintextSecret + "\n", readOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeUploadTestConfig(t, tc.content)
			if tc.readOnly {
				if errChmod := os.Chmod(path, 0o400); errChmod != nil {
					t.Fatalf("chmod config: %v", errChmod)
				}
				t.Cleanup(func() {
					if errChmod := os.Chmod(path, 0o600); errChmod != nil {
						t.Errorf("restore config permissions: %v", errChmod)
					}
				})
				if file, errOpen := os.OpenFile(path, os.O_WRONLY, 0); errOpen == nil {
					if errClose := file.Close(); errClose != nil {
						t.Errorf("close config: %v", errClose)
					}
					t.Skip("read-only file stays writable for this user")
				}
			}

			if errPrepare := PrepareConfigFileForUpload(path); errPrepare == nil {
				t.Fatal("PrepareConfigFileForUpload() reported success for a secret it could not hash into the file")
			}

			if saved := readUploadTestConfig(t, path); saved != tc.content {
				t.Fatalf("config rewritten to %q, want it untouched", saved)
			}
		})
	}
}

// Hashing replaces only the effective key. A YAML anchor keeps the plaintext at its
// source, and rewriting the source could change other settings sharing it, so the file
// must be refused and left as it was; otherwise a later call would find the key hashed
// and accept the file with the plaintext still at the anchor.
func TestPrepareConfigFileForUploadRefusesPlaintextKeptByReferences(t *testing.T) {
	anchoredLegacy := "defaults: &legacy\n  secret-key: " + uploadTestPlaintextSecret + "\nremote-management: *legacy\nmanagement:\n  secret-key: "
	for name, content := range map[string]string{
		"mapping anchor": "defaults: &management\n  secret-key: " + uploadTestPlaintextSecret + "\nmanagement: *management\n",
		"merge key":      "defaults: &management\n  secret-key: " + uploadTestPlaintextSecret + "\nmanagement:\n  <<: *management\n  allow-remote: true\n",
		// The overridden legacy secret is dropped from remote-management, but its anchor
		// still holds the plaintext.
		"anchored legacy beside plaintext v8": anchoredLegacy + "current-plaintext-secret\n",
		"anchored legacy beside hashed v8":    anchoredLegacy + "'" + uploadTestBcrypt(t) + "'\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := writeUploadTestConfig(t, content)

			for attempt := 1; attempt <= 2; attempt++ {
				if errPrepare := PrepareConfigFileForUpload(path); errPrepare == nil {
					t.Fatalf("attempt %d: PrepareConfigFileForUpload() reported success, but the file still holds the plaintext secret:\n%s", attempt, readUploadTestConfig(t, path))
				}
			}

			if saved := readUploadTestConfig(t, path); saved != content {
				t.Fatalf("refused config rewritten to %q, want it untouched", saved)
			}
		})
	}
}

// Startup removes every overridden spelling, so a shadowed plaintext secret never
// stays on disk unhashed. Settings with a single spelling are left alone.
func TestStartupRemovesShadowedPlaintextSecret(t *testing.T) {
	hashed, errHash := bcrypt.GenerateFromPassword([]byte("already-hashed"), bcrypt.MinCost)
	if errHash != nil {
		t.Fatal(errHash)
	}
	legacy := "remote-management:\n  secret-key: legacy-plaintext\n  allow-remote: true\nport: 8317\nserver:\n  port: 9000\n"
	for name, tc := range map[string]struct {
		active string
		check  func(secret string) bool
	}{
		"active plaintext": {"active-plaintext", func(secret string) bool {
			return bcrypt.CompareHashAndPassword([]byte(secret), []byte("active-plaintext")) == nil
		}},
		"active hashed": {"'" + string(hashed) + "'", func(secret string) bool { return secret == string(hashed) }},
		"active null":   {"null", func(secret string) bool { return secret == "" }},
	} {
		t.Run(name, func(t *testing.T) {
			path := writeUploadTestConfig(t, "management:\n  secret-key: "+tc.active+"\n"+legacy)
			cfg, err := LoadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			saved := readUploadTestConfig(t, path)
			if strings.Contains(saved, "-plaintext") {
				t.Fatalf("plaintext secret left on disk:\n%s", saved)
			}
			reloaded, err := LoadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.check(reloaded.RemoteManagement.SecretKey) || reloaded.RemoteManagement.SecretKey != cfg.RemoteManagement.SecretKey {
				t.Fatalf("unexpected effective secret:\n%s", saved)
			}
			if !strings.Contains(saved, "allow-remote: true") || !strings.Contains(saved, "port: 9000") || strings.Contains(saved, "port: 8317") {
				t.Fatalf("expected only the overridden port to be removed:\n%s", saved)
			}
			if readUploadTestConfig(t, path) != saved {
				t.Fatal("second load changed the file")
			}
		})
	}
}

func TestConfigUploadAllowsMatchingTextOutsideManagementAliases(t *testing.T) {
	for name, content := range map[string]string{
		"scalar anchor": "password: &password " + uploadTestPlaintextSecret + "\nmanagement:\n  secret-key: *password\n",
		"shared anchor": "management: &management\n  secret-key: " + uploadTestPlaintextSecret + "\nother: *management\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := writeUploadTestConfig(t, content)
			if _, err := LoadConfig(path); err != nil {
				t.Fatal(err)
			}
			saved := readUploadTestConfig(t, path)
			assertUploadTestHashed(t, saved, "management")
			if !strings.Contains(saved, uploadTestPlaintextSecret) {
				t.Fatal("changed unrelated anchor value")
			}
			if err := PrepareConfigFileForUpload(path); err != nil {
				t.Fatal(err)
			}
			if readUploadTestConfig(t, path) != saved {
				t.Fatal("repeated preparation changed the file")
			}
		})
	}
}

// config.example.yaml documents that the preferred spelling wins and the others are
// removed on load. Unknown keys stay.
func TestStartupKeepsOnlyThePreferredSpelling(t *testing.T) {
	const aliasAndLegacy = "oauth:\n  providers:\n    claude:\n      header-defaults:\n        user-agent: alias\nclaude-header-defaults:\n  user-agent: legacy\n  os: MacOS\n"
	for name, tc := range map[string]struct {
		raw         string
		keeps, gone []string
	}{
		"v8 over legacy":    {"server:\n  port: 9000\nport: 8317 # old\nunknown: 1 # keep\n", []string{"port: 9000", "unknown: 1 # keep"}, []string{"8317"}},
		"alias over legacy": {aliasAndLegacy, []string{"user-agent: alias", "os: MacOS"}, []string{"legacy"}},
		"v8 over alias and legacy": {
			"upstream:\n  claude:\n    header-defaults:\n      user-agent: v8\n" + aliasAndLegacy,
			[]string{"user-agent: v8", "os: MacOS"}, []string{"alias", "legacy"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := writeUploadTestConfig(t, tc.raw)
			if _, err := LoadConfig(path); err != nil {
				t.Fatal(err)
			}
			uploaded, err := PrepareConfigBytesForUploadWithOptional([]byte(tc.raw), false)
			if err != nil {
				t.Fatal(err)
			}
			for way, text := range map[string]string{"load": readUploadTestConfig(t, path), "upload": string(uploaded)} {
				for _, want := range tc.keeps {
					if !strings.Contains(text, want) {
						t.Errorf("%s lost %q:\n%s", way, want, text)
					}
				}
				for _, unwanted := range tc.gone {
					if strings.Contains(text, unwanted) {
						t.Errorf("%s kept %q:\n%s", way, unwanted, text)
					}
				}
			}
		})
	}
}
