package localapp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const catalogV1 = `{
  "generated_at": "2026-12-30T00:00:00Z",
  "books": [
    {
      "id": "book-1",
      "active": true,
      "metadata": {"title": "第一版目录"},
      "versions": [{"source_url": "https://example.invalid/one.pdf", "file_size": 100, "first_seen_at": "2026-12-30T00:00:00Z"}]
    }
  ]
}
`
const catalogV2 = `{"generated_at":"2026-12-30T01:00:00Z","books":[{"id":"book-1","active":true,"metadata":{"title":"更新后的目录"},"versions":[{"source_url":"https://example.invalid/one.pdf","file_size":100,"first_seen_at":"2026-12-30T00:00:00Z"}]},{"id":"book-2","active":true,"metadata":{"title":"新书"},"versions":[{"source_url":"https://example.invalid/two.pdf","file_size":200,"first_seen_at":"2026-12-30T01:00:00Z"}]}]}`

type memoryCatalogKeys struct {
	secret   string
	fail     error
	lastUser string
}

func (m *memoryCatalogKeys) Get(service, user string) (string, error) {
	m.lastUser = user
	if m.fail != nil {
		return "", m.fail
	}
	if m.secret == "" {
		return "", errors.New("secret not found")
	}
	return m.secret, nil
}

func (m *memoryCatalogKeys) Set(service, user, secret string) error {
	m.lastUser = user
	if m.fail != nil {
		return m.fail
	}
	m.secret = secret
	return nil
}

func useCatalogTestKeys(t *testing.T) *memoryCatalogKeys {
	t.Helper()
	old := catalogKeys
	store := &memoryCatalogKeys{}
	catalogKeys = store
	t.Cleanup(func() { catalogKeys = old })
	return store
}

func TestLoadCatalogCachedFetchVerifyEncryptAndRevalidate(t *testing.T) {
	keys := useCatalogTestKeys(t)
	cachePath := filepath.Join(t.TempDir(), ".catalog.json")
	var changed atomic.Bool
	var requests atomic.Int32
	var sawIfNoneMatch atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("X-ND-AUTH") != "" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("catalogue fetch must not carry credentials")
		}
		if r.Header.Get("If-None-Match") == `"v1"` {
			sawIfNoneMatch.Store(true)
		}
		ifNoneMatch := r.Header.Get("If-None-Match")
		if ifNoneMatch == `"v2"` || (!changed.Load() && ifNoneMatch == `"v1"`) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if changed.Load() {
			w.Header().Set("ETag", `"v2"`)
			w.Header().Set("Last-Modified", "Tue, 30 Dec 2026 01:00:00 GMT")
			_, _ = w.Write([]byte(catalogV2))
			return
		}
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Last-Modified", "Tue, 30 Dec 2026 00:00:00 GMT")
		_, _ = w.Write([]byte(catalogV1))
	}))
	defer server.Close()

	first, err := LoadCatalogCached(context.Background(), cachePath, server.URL+"/data/catalog.json", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if !first.Updated || first.NotModified || first.Offline || first.Site.Books[0].Metadata.Title != "第一版目录" {
		t.Fatalf("unexpected first result: %+v", first)
	}
	if len(first.SHA256) != 64 || first.ETag != `"v1"` || first.FetchedAt == "" {
		t.Fatalf("bad cache metadata: %+v", first)
	}
	if keys.lastUser != catalogKeyringAccount {
		t.Fatalf("catalogue key account = %q", keys.lastUser)
	}
	sealed, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(sealed), "第一版目录") || strings.Contains(string(sealed), "generated_at") || strings.Contains(string(sealed), `"books"`) {
		t.Fatal("catalogue cache contains plaintext metadata")
	}
	if runtime.GOOS != "windows" {
		info, _ := os.Stat(cachePath)
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("cache mode = %o, want 600", info.Mode().Perm())
		}
	}

	// The next launch verifies the cache, sends its ETag, and accepts HTTP 304.
	second, err := LoadCatalogCached(context.Background(), cachePath, server.URL+"/data/catalog.json", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if !second.NotModified || second.Updated || second.Offline || !sawIfNoneMatch.Load() {
		t.Fatalf("conditional revalidation did not reuse verified cache: %+v", second)
	}
	// With no flag, the saved source URL is rechecked, never a bundled fixture.
	third, err := LoadCatalogCached(context.Background(), cachePath, "", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if !third.NotModified || third.URL != server.URL+"/data/catalog.json" {
		t.Fatalf("cached source URL was not reused: %+v", third)
	}

	changed.Store(true)
	fourth, err := LoadCatalogCached(context.Background(), cachePath, server.URL+"/data/catalog.json", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if !fourth.Updated || fourth.NotModified || len(fourth.Site.Books) != 2 || fourth.ETag != `"v2"` {
		t.Fatalf("remote update not applied: %+v", fourth)
	}
	fifth, err := LoadCatalogCached(context.Background(), cachePath, "", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if !fifth.NotModified || fifth.ETag != `"v2"` || len(fifth.Site.Books) != 2 {
		t.Fatalf("updated cache was not persisted: %+v", fifth)
	}
	if requests.Load() != 5 {
		t.Fatalf("startup checks = %d, want 5", requests.Load())
	}
}

func TestLoadCatalogCachedOfflineUsesOnlyVerifiedSameOriginCache(t *testing.T) {
	useCatalogTestKeys(t)
	cachePath := filepath.Join(t.TempDir(), ".catalog.json")
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte(catalogV1))
	}))
	if _, err := LoadCatalogCached(context.Background(), cachePath, server.URL+"/data/catalog.json", server.Client()); err != nil {
		t.Fatal(err)
	}
	server.Close()

	offline, err := LoadCatalogCached(context.Background(), cachePath, "", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if !offline.Offline || offline.Updated || offline.NotModified || offline.Site.Books[0].ID != "book-1" {
		t.Fatalf("offline fallback wrong: %+v", offline)
	}
	if requests.Load() != 1 {
		t.Fatal("offline call should still attempt one startup check")
	}

	// A different source must not silently reuse the unrelated cached catalogue.
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL + "/other/catalog.json"
	dead.Close()
	if result, err := LoadCatalogCached(context.Background(), cachePath, deadURL, dead.Client()); err == nil || result != nil {
		t.Fatalf("different source reused cached catalogue: result=%+v err=%v", result, err)
	}

	// Tampered ciphertext fails AES-GCM authentication and is never used offline.
	original, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	var envelope encryptedPayload
	if err := json.Unmarshal(original, &envelope); err != nil {
		t.Fatal(err)
	}
	ciphertext, _ := os.ReadFile(cachePath)
	tampered := append(append([]byte{}, ciphertext[:len(ciphertext)-3]...), []byte("AAA\n")...)
	if err := os.WriteFile(cachePath, tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	if result, err := LoadCatalogCached(context.Background(), cachePath, "", server.Client()); err == nil || result != nil {
		t.Fatalf("tampered cache was accepted: result=%+v err=%v", result, err)
	}
	if result, err := LoadCatalogCached(context.Background(), cachePath, server.URL+"/data/catalog.json", server.Client()); err == nil || result != nil {
		t.Fatalf("tampered cache was accepted for explicit source: result=%+v err=%v", result, err)
	}
	if err := os.WriteFile(cachePath, original, 0o600); err != nil {
		t.Fatal(err)
	}

	// Valid encryption is not enough: plaintext must still match its stored SHA-256.
	badEntry, err := sealCachedCatalog(cachedCatalog{
		URL: server.URL + "/data/catalog.json", FetchedAt: time.Now().UTC().Format(time.RFC3339),
		SHA256: strings.Repeat("0", 64), Catalog: []byte(catalogV1),
	})
	if err != nil {
		t.Fatal(err)
	}
	badPath := filepath.Join(t.TempDir(), ".catalog.json")
	if err := os.WriteFile(badPath, badEntry, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readCatalogCache(badPath); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("hash mismatch not rejected: %v", err)
	}
}

func TestLoadCatalogCachedFirstRunNeedsNetworkAndKeyring(t *testing.T) {
	cachePath := filepath.Join(t.TempDir(), ".catalog.json")
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL + "/catalog.json"
	dead.Close()
	if result, err := LoadCatalogCached(context.Background(), cachePath, deadURL, dead.Client()); err == nil || result != nil || !strings.Contains(err.Error(), "没有可验证的本地缓存") {
		t.Fatalf("first run without network should fail clearly: result=%+v err=%v", result, err)
	}
	if result, err := LoadCatalogCached(context.Background(), cachePath, "", dead.Client()); err == nil || result != nil || !strings.Contains(err.Error(), "尚未配置课迹目录地址") {
		t.Fatalf("first run without source should explain how to configure: result=%+v err=%v", result, err)
	}
	if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
		t.Fatalf("failed first run left a cache file: %v", err)
	}

	keys := useCatalogTestKeys(t)
	keys.fail = errors.New("keychain unavailable")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(catalogV1))
	}))
	defer server.Close()
	if result, err := LoadCatalogCached(context.Background(), cachePath, server.URL+"/catalog.json", server.Client()); err == nil || result != nil || !strings.Contains(err.Error(), "钥匙串") {
		t.Fatalf("missing keyring should not degrade to plaintext: result=%+v err=%v", result, err)
	}
	if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
		t.Fatalf("keyring failure left a cache file: %v", err)
	}
}

func TestLoadCatalogOnlyReadsPublicKejiDocument(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-ND-AUTH") != "" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("catalogue download must not carry credentials")
		}
		_, _ = w.Write([]byte(`{"generated_at":"2026-12-30T00:00:00Z","books":[{"id":"b","active":true,"versions":[]}]}`))
	}))
	defer server.Close()
	site, err := LoadCatalog(context.Background(), server.URL+"/data/catalog.json", server.Client())
	if err != nil || len(site.Books) != 1 || site.Books[0].ID != "b" {
		t.Fatalf("load error = %v, site = %+v", err, site)
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "private", http.StatusForbidden)
	}))
	defer bad.Close()
	if _, err := LoadCatalog(context.Background(), bad.URL, bad.Client()); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("unexpected non-200 error: %v", err)
	}
	if _, err := ParseCatalog([]byte(`{"books":[]}`)); err == nil {
		t.Fatal("catalog without generated_at was accepted")
	}
	if _, err := ParseCatalog([]byte(`{"generated_at":"x"}`)); err == nil {
		t.Fatal("catalog without books was accepted")
	}
}
