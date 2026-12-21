package config

import (
	"bytes"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"
	"golang.org/x/crypto/bcrypt"
	textunicode "golang.org/x/text/encoding/unicode"
)

func TestConfigUploadAllowsMatchingTextAcrossDocuments(t *testing.T) {
	t.Setenv("CONFIG_TEST_MGMT_KEY", "port")
	const tail = "---\nAuthorization: Bearer port\nextra: port\nother: transport\nexpanded: ${CONFIG_TEST_MGMT_KEY}\nencoded: !!binary cG9ydA==\n"
	for _, section := range []string{"management", "remote-management"} {
		t.Run(section, func(t *testing.T) {
			raw := "# Server port\nport: 8317 # port\n" + section + ": {secret-key: port}\n" + tail
			path := writeUploadTestConfig(t, raw)
			cfg, err := LoadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			saved := readUploadTestConfig(t, path)
			hash, _ := uploadTestSecret(t, saved, section)
			if hash != cfg.RemoteManagement.SecretKey || bcrypt.CompareHashAndPassword([]byte(hash), []byte("port")) != nil {
				t.Fatal("management key was not hashed on disk")
			}
			if !strings.Contains(saved, "# Server port") || !strings.Contains(saved, "port: 8317 # port") || !strings.HasSuffix(saved, tail) {
				t.Fatal("changed unrelated settings or comments")
			}
			if errVerify := VerifyConfigBytesForUpload([]byte(saved)); errVerify != nil {
				t.Fatal(errVerify)
			}
			codec := textunicode.UTF16(textunicode.BigEndian, textunicode.UseBOM)
			utf16, errEncode := codec.NewEncoder().Bytes([]byte(raw))
			if errEncode != nil {
				t.Fatal(errEncode)
			}
			for _, data := range [][]byte{[]byte(raw), utf16} {
				prepared, errPrepare := PrepareConfigBytesForUploadWithOptional(data, false)
				if errPrepare != nil || VerifyConfigBytesForUpload(prepared) != nil {
					t.Fatalf("prepare upload: %v", errPrepare)
				}
			}
		})
	}
}

func TestConfigUploadRejectsInvalidNullManagementKey(t *testing.T) {
	raw := []byte("management: {secret-key: ''}\n<<: {management: {secret-key: !!null invalid}}\n")
	if err := VerifyConfigBytesForUpload(raw); err == nil {
		t.Fatal("accepted invalid null in shadowed management setting")
	}
}

func TestConfigSaveAllowsManagementKeyMatchingPortSubstring(t *testing.T) {
	path := writeUploadTestConfig(t, "management: {secret-key: port}\nport: 8317 # port\n")
	hash := uploadTestBcrypt(t)
	if err := SaveConfigPreserveCommentsUpdateNestedScalar(path, []string{"management", "secret-key"}, hash); err != nil {
		t.Fatal(err)
	}
	saved := readUploadTestConfig(t, path)
	if got, _ := uploadTestSecret(t, saved, "management"); got != hash || !strings.Contains(saved, "port: 8317 # port") {
		t.Fatal("unexpected scalar update")
	}
}

func TestConfigSaveAllowsMatchingBinaryArchive(t *testing.T) {
	const suffix = "--- # retained document\r\nunchanged: true\r\n"
	encoded := base64.StdEncoding.EncodeToString([]byte("Bearer " + uploadTestPlaintextSecret))
	binaryField := "obsolete: !!binary " + encoded + "\n"
	path := writeUploadTestConfig(t, "config-version: 8\nmanagement: {secret-key: "+uploadTestPlaintextSecret+"}\n"+binaryField+suffix)
	loaded, err := LoadConfig(path)
	if err != nil || !looksLikeBcrypt(loaded.RemoteManagement.SecretKey) {
		t.Fatalf("expected a hashed key: %v", err)
	}
	loaded.Port = 9443
	if errSave := SaveConfigPreserveComments(path, loaded); errSave != nil {
		t.Fatalf("save with matching archive: %v", errSave)
	}
	prepared, errPrepare := PrepareConfigFileForUploadWithOptional(path, false)
	if errPrepare != nil || !bytes.Contains(prepared, []byte(encoded)) || bytes.Contains(prepared, []byte(uploadTestPlaintextSecret)) || !bytes.Contains(prepared, []byte("port: 9443")) || !bytes.HasSuffix(prepared, []byte(suffix)) {
		t.Fatalf("upload failed or lost archive, edit or suffix: %v", errPrepare)
	}
}

func TestConfigPreparedSeedRejectsMalformedShadowedKey(t *testing.T) {
	valid := []byte("management: {secret-key: ''}\nremote-management: {secret-key: ''}\n")
	prepared, err := PrepareConfigBytesForUploadWithOptional(valid, false)
	if err != nil || !IsPreparedConfigFromSeed(valid, prepared) {
		t.Fatalf("valid seed rewrite was not recognized: %v", err)
	}
	seed := []byte("management: {secret-key: ''}\nremote-management: {secret-key: [invalid]}\n")
	if _, errPrepare := PrepareConfigBytesForUploadWithOptional(seed, false); errPrepare != errManagementKeyType {
		t.Fatalf("expected a malformed management key error, got %v", errPrepare)
	}
	if IsPreparedConfigFromSeed(seed, prepared) {
		t.Fatal("accepted a rewrite that removed a malformed legacy management key")
	}
}

func TestConfigPreparedSeedAllowsMatchingHeader(t *testing.T) {
	seed := []byte("management: {secret-key: " + uploadTestPlaintextSecret + "}\n")
	prepared, err := PrepareConfigBytesForUploadWithOptional(seed, false)
	if err != nil || !IsPreparedConfigFromSeed(seed, prepared) {
		t.Fatalf("safe startup rewrite was not recognized: %v", err)
	}
	const tail = "---\nAuthorization: Bearer " + uploadTestPlaintextSecret + "\n"
	if !IsPreparedConfigFromSeed(append(seed, tail...), append(prepared, tail...)) {
		t.Fatal("matching header prevented seed recognition")
	}
}

func TestConfigUploadAllowsMatchingEncodedHashSpelling(t *testing.T) {
	const hash = "$2a$10$" + "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	encoded := base64.StdEncoding.EncodeToString([]byte(hash))
	secret := encoded[:12]
	raw := "management: {secret-key: " + secret + "}\n---\nmanagement: {secret-key: !!binary " + encoded + "}\n"
	if prepared, err := PrepareConfigBytesForUploadWithOptional([]byte(raw), false); prepared == nil || err != nil {
		t.Fatalf("upload rejected an encoded hash: %v", err)
	}
}

func TestConfigUploadRecognizesSafeHashEvenWithShortKey(t *testing.T) {
	// The default bcrypt cost always contains this key. The generated hash
	// and coincidental occurrences elsewhere must be accepted.
	const raw = "server: {server-id: aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa}\nmanagement: {secret-key: '10'}\n"
	prepared, err := PrepareConfigBytesForUploadWithOptional([]byte(raw), false)
	if err != nil || !bytes.Contains(prepared, []byte("$2a$10$")) {
		t.Fatalf("bcrypt cost was mistaken for a retained short key: %v", err)
	}
	for _, tail := range []string{"---\nAuthorization: Bearer 10\n", "---\ncoincidental: version 2104\n"} {
		if prepared, err := PrepareConfigBytesForUploadWithOptional([]byte(raw+tail), false); prepared == nil || err != nil {
			t.Fatalf("short candidate blocked upload: %v", err)
		}
	}
}
