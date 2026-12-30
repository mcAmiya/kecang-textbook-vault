package smartedu

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type memoryKeyStore struct {
	mu     sync.Mutex
	values map[string]string
}

func (m *memoryKeyStore) Get(service, user string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	value, ok := m.values[service+"\x00"+user]
	if !ok {
		return "", errors.New("not found")
	}
	return value, nil
}

func (m *memoryKeyStore) Set(service, user, secret string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.values == nil {
		m.values = map[string]string{}
	}
	m.values[service+"\x00"+user] = secret
	return nil
}

func TestMain(m *testing.M) {
	credentialKeyStore = &memoryKeyStore{values: map[string]string{}}
	os.Exit(m.Run())
}

func testCredentials() *Credentials {
	return &Credentials{
		Token: map[string]any{"access_token": "secret-access-token", "mac_key": "secret-mac-key", "user_id": "user-2026"}, DiffMS: 4321,
	}
}

func TestCredentialsEncryptedAtRest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", ".token.json")
	creds := testCredentials()
	if err := SaveCredentials(path, creds); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("permissions = %o", info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, plaintext := range []string{"secret-access-token", "secret-mac-key", "access_token", "mac_key", "user-2026"} {
		if strings.Contains(string(raw), plaintext) {
			t.Fatalf("credential file leaks %q", plaintext)
		}
	}
	var envelope encryptedTokenFile
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Version != tokenFileVersion || envelope.Algorithm != "AES-256-GCM" || envelope.Nonce == "" || envelope.Ciphertext == "" {
		t.Fatalf("unexpected envelope %+v", envelope)
	}
	loaded, err := LoadCredentials(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.AccessToken() != "secret-access-token" || loaded.MacKey() != "secret-mac-key" || loaded.DiffMS != 4321 {
		t.Fatalf("loaded credentials = %+v", loaded.Token)
	}
}

func TestCredentialsUseFreshNonceAndRejectTampering(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "one.json")
	second := filepath.Join(dir, "two.json")
	if err := SaveCredentials(first, testCredentials()); err != nil {
		t.Fatal(err)
	}
	if err := SaveCredentials(second, testCredentials()); err != nil {
		t.Fatal(err)
	}
	firstRaw, _ := os.ReadFile(first)
	secondRaw, _ := os.ReadFile(second)
	var a, b encryptedTokenFile
	if err := json.Unmarshal(firstRaw, &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(secondRaw, &b); err != nil {
		t.Fatal(err)
	}
	if a.Nonce == b.Nonce || a.Ciphertext == b.Ciphertext {
		t.Fatal("saving twice reused a nonce or ciphertext")
	}

	var tampered encryptedTokenFile
	if err := json.Unmarshal(firstRaw, &tampered); err != nil {
		t.Fatal(err)
	}
	symbols := []rune(tampered.Ciphertext)
	if symbols[0] == 'A' {
		symbols[0] = 'B'
	} else {
		symbols[0] = 'A'
	}
	tampered.Ciphertext = string(symbols)
	data, _ := json.Marshal(tampered)
	if err := os.WriteFile(first, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadCredentials(first); err == nil || !strings.Contains(err.Error(), "无法解密") {
		t.Fatalf("tampered ciphertext error = %v", err)
	}
}

func TestCredentialsDoNotFallbackToPlaintext(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".token.json")
	legacy, _ := json.Marshal(testCredentials())
	if err := os.WriteFile(path, legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadCredentials(path); err == nil {
		t.Fatal("plaintext credentials were accepted")
	}

	saved := credentialKeyStore
	credentialKeyStore = &memoryKeyStore{values: map[string]string{}}
	defer func() { credentialKeyStore = saved }()
	encryptedPath := filepath.Join(t.TempDir(), ".token.json")
	if err := SaveCredentials(encryptedPath, testCredentials()); err != nil {
		t.Fatal(err)
	}
	// Replace the key with another valid random key: decryption must fail and
	// must not silently fall back to an unencrypted representation.
	credentialKeyStore = &memoryKeyStore{values: map[string]string{
		tokenKeyringService + "\x00" + tokenKeyringAccount: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
	}}
	if _, err := LoadCredentials(encryptedPath); err == nil || !strings.Contains(err.Error(), "无法解密") {
		t.Fatalf("wrong key error = %v", err)
	}
}

func TestCredentialSaveDoesNotFallbackWhenKeychainFails(t *testing.T) {
	if _, err := (&memoryKeyStore{}).Get("service", "account"); err == nil {
		t.Fatal("empty key store should report missing")
	}
	saved := credentialKeyStore
	credentialKeyStore = failingKeyStore{}
	defer func() { credentialKeyStore = saved }()
	path := filepath.Join(t.TempDir(), ".token.json")
	if err := SaveCredentials(path, testCredentials()); err == nil {
		t.Fatal("save succeeded without an encryption key")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("credential file exists after keychain failure: %v", err)
	}
}

type failingKeyStore struct{}

func (failingKeyStore) Get(string, string) (string, error) {
	return "", errors.New("keychain unavailable")
}
func (failingKeyStore) Set(string, string, string) error { return errors.New("keychain unavailable") }

func TestDefaultTokenPathIsHiddenBesideExecutable(t *testing.T) {
	path, err := DefaultTokenPath()
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(path) != ".token.json" {
		t.Fatalf("token file name = %q", filepath.Base(path))
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(path) != filepath.Dir(executable) {
		t.Fatalf("token directory = %q, executable directory = %q", filepath.Dir(path), filepath.Dir(executable))
	}
}

func TestTokenErrorNeverContainsSecret(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".token.json")
	if err := SaveCredentials(path, testCredentials()); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	raw = []byte(strings.Replace(string(raw), `"ciphertext": "`, `"ciphertext": "AAAA`, 1))
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadCredentials(path)
	if err == nil {
		t.Fatal("expected decryption error")
	}
	if strings.Contains(err.Error(), "secret-access-token") || strings.Contains(err.Error(), "secret-mac-key") {
		t.Fatalf("error leaks a secret: %v", err)
	}
}
