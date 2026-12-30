package localapp

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"textbook-sync/local-app/catalogtrust"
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

const (
	catalogV1Generated = "2026-12-30T00:00:00Z"
	catalogV2Generated = "2026-12-30T01:00:00Z"
)

var (
	catalogV1Published = time.Date(2026, 12, 30, 0, 0, 1, 0, time.UTC)
	catalogV2Published = time.Date(2026, 12, 30, 1, 0, 1, 0, time.UTC)
)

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

type catalogBundleFactory struct {
	t        *testing.T
	keyID    string
	seed     []byte
	keysJSON []byte
}

func newCatalogBundleFactory(t *testing.T, keyID string, seedByte byte) *catalogBundleFactory {
	t.Helper()
	seed := bytes.Repeat([]byte{seedByte}, ed25519.SeedSize)
	public := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	keysJSON, err := json.Marshal(trustedCatalogKeysWire{
		SchemaVersion: 1,
		Keys:          map[string]string{keyID: base64.StdEncoding.EncodeToString(public)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &catalogBundleFactory{t: t, keyID: keyID, seed: seed, keysJSON: keysJSON}
}

func (f *catalogBundleFactory) signWith(keyID string, seed []byte, catalog []byte, generatedAt string, publishedAt time.Time) []byte {
	f.t.Helper()
	sum := sha256.Sum256(catalog)
	digest := hex.EncodeToString(sum[:])
	published := publishedAt.UTC().Format(time.RFC3339Nano)
	message := catalogBundleSigningMessage(keyID, published, generatedAt, digest, len(catalog))
	signature := ed25519.Sign(ed25519.NewKeyFromSeed(seed), message)
	bundle := catalogBundleWire{
		SchemaVersion:      catalogBundleSchemaVersion,
		KeyID:              keyID,
		PublishedAt:        published,
		CatalogGeneratedAt: generatedAt,
		CatalogSHA256:      digest,
		CatalogSize:        len(catalog),
		CatalogBase64:      base64.StdEncoding.EncodeToString(catalog),
		Signature:          base64.StdEncoding.EncodeToString(signature),
	}
	raw, err := json.Marshal(bundle)
	if err != nil {
		f.t.Fatal(err)
	}
	return raw
}

func (f *catalogBundleFactory) sign(catalog []byte, generatedAt string, publishedAt time.Time) []byte {
	f.t.Helper()
	return f.signWith(f.keyID, f.seed, catalog, generatedAt, publishedAt)
}

// useCatalogTestEnv swaps the pinned trust key, embedded release snapshot and
// keychain store for deterministic test values. A nil embeddedRaw means the
// source-build placeholder, not a snapshot.
func useCatalogTestEnv(t *testing.T, embeddedRaw []byte) (*memoryCatalogKeys, *catalogBundleFactory) {
	t.Helper()
	oldKeys := catalogKeys
	oldTrust := embeddedTrustKeysJSON
	oldBundle := embeddedReleaseBundle
	factory := newCatalogBundleFactory(t, "test-catalog-key", 0x42)
	store := &memoryCatalogKeys{}
	catalogKeys = store
	embeddedTrustKeysJSON = factory.keysJSON
	if embeddedRaw == nil {
		embeddedRaw = []byte(releaseSnapshotPlaceholder)
	}
	embeddedReleaseBundle = embeddedRaw
	t.Cleanup(func() {
		catalogKeys = oldKeys
		embeddedTrustKeysJSON = oldTrust
		embeddedReleaseBundle = oldBundle
	})
	return store, factory
}

type catalogBundleServer struct {
	t            *testing.T
	server       *httptest.Server
	mu           sync.Mutex
	raw          []byte
	etag         string
	lastModified string
	lastIfNone   string
	requests     atomic.Int32
	closeOnce    sync.Once
}

func newCatalogBundleServer(t *testing.T, raw []byte, etag, lastModified string) *catalogBundleServer {
	t.Helper()
	s := &catalogBundleServer{t: t, raw: raw, etag: etag, lastModified: lastModified}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requests.Add(1)
		if r.URL.Path != "/data/catalog.bundle.json" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("X-ND-AUTH") != "" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("catalogue fetch must never carry official credentials")
		}
		s.mu.Lock()
		raw, etag, lastModified, ifNone := s.raw, s.etag, s.lastModified, r.Header.Get("If-None-Match")
		s.lastIfNone = ifNone
		s.mu.Unlock()
		if etag != "" && ifNone == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
		if lastModified != "" {
			w.Header().Set("Last-Modified", lastModified)
		}
		_, _ = w.Write(raw)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *catalogBundleServer) URL() string          { return s.server.URL + "/data/catalog.bundle.json" }
func (s *catalogBundleServer) Client() *http.Client { return s.server.Client() }
func (s *catalogBundleServer) Close()               { s.closeOnce.Do(s.server.Close) }
func (s *catalogBundleServer) set(raw []byte, etag, lastModified string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.raw, s.etag, s.lastModified = raw, etag, lastModified
}
func (s *catalogBundleServer) sawIfNoneMatch() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastIfNone
}

func TestLoadCatalogCachedVerifiesEncryptsAndRevalidatesSignedUpdates(t *testing.T) {
	keys, factory := useCatalogTestEnv(t, nil)
	cachePath := filepath.Join(t.TempDir(), ".catalog.json")
	v1 := factory.sign([]byte(catalogV1), catalogV1Generated, catalogV1Published)
	srv := newCatalogBundleServer(t, v1, `"v1"`, "Tue, 30 Dec 2026 00:00:01 GMT")

	first, err := LoadCatalogCached(context.Background(), cachePath, srv.URL(), srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	if !first.Updated || first.NotModified || first.Offline || first.Fallback || first.Origin != "remote" ||
		first.Site.Books[0].Metadata.Title != "第一版目录" || first.SHA256 != hashCatalog([]byte(catalogV1)) ||
		first.BundleSHA256 != hashCatalog(v1) || len(first.SHA256) != 64 {
		t.Fatalf("unexpected first result: %+v", first)
	}
	if first.ETag != `"v1"` || first.FetchedAt == "" || keys.lastUser != catalogKeyringAccount {
		t.Fatalf("bad cache metadata or key account: %+v %q", first, keys.lastUser)
	}
	sealed, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, plaintext := range []string{"第一版目录", "generated_at", "catalog_base64", "published_at"} {
		if strings.Contains(string(sealed), plaintext) {
			t.Fatalf("encrypted cache leaked plaintext %q", plaintext)
		}
	}
	if runtime.GOOS != "windows" {
		info, _ := os.Stat(cachePath)
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("cache mode = %o, want 600", info.Mode().Perm())
		}
	}

	// Every startup checks the network: the next two launches send the cached
	// ETag, receive 304 and revalidate both encryption and signature offline.
	second, err := LoadCatalogCached(context.Background(), cachePath, srv.URL(), srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	if !second.NotModified || second.Updated || second.Origin != "cache" || srv.sawIfNoneMatch() != `"v1"` {
		t.Fatalf("conditional revalidation did not reuse verified cache: %+v header=%q", second, srv.sawIfNoneMatch())
	}
	third, err := LoadCatalogCached(context.Background(), cachePath, "", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	if !third.NotModified || third.URL != srv.URL() || third.Origin != "cache" {
		t.Fatalf("cached source URL was not rechecked: %+v", third)
	}

	v2 := factory.sign([]byte(catalogV2), catalogV2Generated, catalogV2Published)
	srv.set(v2, `"v2"`, "Tue, 30 Dec 2026 01:00:01 GMT")
	fourth, err := LoadCatalogCached(context.Background(), cachePath, srv.URL(), srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	if !fourth.Updated || fourth.NotModified || fourth.Origin != "remote" || len(fourth.Site.Books) != 2 || fourth.ETag != `"v2"` {
		t.Fatalf("signed remote update not applied: %+v", fourth)
	}
	fifth, err := LoadCatalogCached(context.Background(), cachePath, "", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	if !fifth.NotModified || fifth.ETag != `"v2"` || len(fifth.Site.Books) != 2 || fifth.Origin != "cache" {
		t.Fatalf("updated encrypted cache was not persisted: %+v", fifth)
	}
	if got := srv.requests.Load(); got != 5 {
		t.Fatalf("startup checks = %d, want 5", got)
	}
}

func TestLoadCatalogCachedRejectsTamperOfflineAndRollback(t *testing.T) {
	_, factory := useCatalogTestEnv(t, nil)
	cachePath := filepath.Join(t.TempDir(), ".catalog.json")
	v1 := factory.sign([]byte(catalogV1), catalogV1Generated, catalogV1Published)
	v2 := factory.sign([]byte(catalogV2), catalogV2Generated, catalogV2Published)
	oldServer := newCatalogBundleServer(t, v1, `"v1"`, "")
	if _, err := LoadCatalogCached(context.Background(), cachePath, oldServer.URL(), oldServer.Client()); err != nil {
		t.Fatal(err)
	}
	oldServer.Close()

	offline, err := LoadCatalogCached(context.Background(), cachePath, "", oldServer.Client())
	if err != nil {
		t.Fatal(err)
	}
	if !offline.Offline || !offline.Fallback || offline.Updated || offline.NotModified || offline.Origin != "cache" ||
		offline.Site.Books[0].Metadata.Title != "第一版目录" {
		t.Fatalf("offline fallback wrong: %+v", offline)
	}
	if got := oldServer.requests.Load(); got != 1 {
		t.Fatalf("offline startup did not attempt a network check: requests=%d", got)
	}

	// A newer signed bundle is needed as the rollback floor.
	current := newCatalogBundleServer(t, v2, `"v2"`, "")
	if result, err := LoadCatalogCached(context.Background(), cachePath, current.URL(), current.Client()); err != nil || !result.Updated {
		t.Fatalf("setup newer cache: result=%+v err=%v", result, err)
	}
	rollback := newCatalogBundleServer(t, v1, `"v1-rollback"`, "")
	rejected, err := LoadCatalogCached(context.Background(), cachePath, rollback.URL(), rollback.Client())
	if err != nil {
		t.Fatal(err)
	}
	if !rejected.Fallback || rejected.Offline || rejected.Updated || rejected.Origin != "cache" ||
		rejected.Site.Books[0].Metadata.Title != "更新后的目录" || !strings.Contains(rejected.Notice, "回滚") {
		t.Fatalf("signed rollback was not rejected in favour of trusted cache: %+v", rejected)
	}

	// A correctly newer timestamp with an invalid signature must not replace
	// the trusted cache; valid AES-GCM cache contents likewise need a valid
	// publisher signature, not just a matching local digest.
	v3 := factory.sign([]byte(catalogV2), catalogV2Generated, catalogV2Published.Add(time.Hour))
	var wire catalogBundleWire
	if err := json.Unmarshal(v3, &wire); err != nil {
		t.Fatal(err)
	}
	wire.PublishedAt = catalogV2Published.Add(2 * time.Hour).UTC().Format(time.RFC3339Nano)
	badSignature, _ := json.Marshal(wire)
	tampered := newCatalogBundleServer(t, badSignature, `"v3-bad"`, "")
	invalid, err := LoadCatalogCached(context.Background(), cachePath, tampered.URL(), tampered.Client())
	if err != nil {
		t.Fatal(err)
	}
	if !invalid.Fallback || invalid.Offline || invalid.Origin != "cache" || !strings.Contains(invalid.Notice, "验签失败") ||
		invalid.Site.Books[0].Metadata.Title != "更新后的目录" {
		t.Fatalf("invalid remote signature did not fall back to verified cache: %+v", invalid)
	}
	entry, verified, err := readCatalogCache(cachePath)
	if err != nil || verified.Site.Books[0].Metadata.Title != "更新后的目录" || entry.BundleSHA256 != hashCatalog(v2) {
		t.Fatalf("rejected remote changed verified cache: entry=%+v verified=%+v err=%v", entry, verified, err)
	}

	// Tampered ciphertext is never accepted, even offline.
	original, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachePath, append(append([]byte{}, original[:len(original)-3]...), []byte("AAA\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if result, err := LoadCatalogCached(context.Background(), cachePath, "", current.Client()); err == nil || result != nil {
		t.Fatalf("tampered ciphertext was accepted: result=%+v err=%v", result, err)
	}
	if err := os.WriteFile(cachePath, original, 0o600); err != nil {
		t.Fatal(err)
	}

	badHash := cachedCatalog{URL: current.URL(), FetchedAt: time.Now().UTC().Format(time.RFC3339), BundleSHA256: strings.Repeat("0", 64), Bundle: v2}
	badHashData, err := sealCachedCatalog(badHash)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachePath, badHashData, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readCatalogCache(cachePath); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("cache hash mismatch not rejected: %v", err)
	}

	badSig := cachedCatalog{URL: current.URL(), FetchedAt: time.Now().UTC().Format(time.RFC3339), BundleSHA256: hashCatalog(badSignature), Bundle: badSignature}
	badSigData, err := sealCachedCatalog(badSig)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachePath, badSigData, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readCatalogCache(cachePath); err == nil || !strings.Contains(err.Error(), "签名") {
		t.Fatalf("correctly encrypted but unsigned cache was accepted: %v", err)
	}

	// A valid remote update may recover from a damaged local cache.
	if result, err := LoadCatalogCached(context.Background(), cachePath, current.URL(), current.Client()); err != nil || result.Origin != "remote" || !result.Updated {
		t.Fatalf("valid remote did not replace damaged cache: result=%+v err=%v", result, err)
	}
}

func TestEmbeddedReleaseSnapshotIsVerifiedAndAllowsOfflineFirstRun(t *testing.T) {
	v2 := newCatalogBundleFactory(t, "test-catalog-key", 0x42).sign([]byte(catalogV2), catalogV2Generated, catalogV2Published)
	_, factory := useCatalogTestEnv(t, v2)
	cachePath := filepath.Join(t.TempDir(), ".catalog.json")
	dead := newCatalogBundleServer(t, nil, "", "")
	deadURL := dead.URL()
	dead.Close()

	offline, err := LoadCatalogCached(context.Background(), cachePath, deadURL, dead.Client())
	if err != nil {
		t.Fatal(err)
	}
	if !offline.Offline || !offline.Fallback || offline.Origin != "embedded" || offline.Updated ||
		offline.Site.Books[0].Metadata.Title != "更新后的目录" || dead.requests.Load() != 0 {
		t.Fatalf("embedded offline first run wrong: %+v requests=%d", offline, dead.requests.Load())
	}
	if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
		t.Fatalf("offline embedded fallback unexpectedly wrote cache: %v", err)
	}

	// Online startup still checks every time. The embedded version is the
	// floor: equal remote is accepted and cached but is not reported as new;
	// a 304 on the next launch reuses the reverified encrypted cache.
	current := newCatalogBundleServer(t, v2, `"embedded-v2"`, "")
	first, err := LoadCatalogCached(context.Background(), cachePath, current.URL(), current.Client())
	if err != nil {
		t.Fatal(err)
	}
	if first.Origin != "remote" || first.Updated || first.Fallback || first.NotModified || first.Offline {
		t.Fatalf("first online check against embedded wrong: %+v", first)
	}
	if _, err := os.Stat(cachePath); err != nil {
		t.Fatalf("first successful online check did not cache verified bundle: %v", err)
	}
	second, err := LoadCatalogCached(context.Background(), cachePath, current.URL(), current.Client())
	if err != nil {
		t.Fatal(err)
	}
	if second.Origin != "cache" || !second.NotModified || second.Updated || second.Fallback {
		t.Fatalf("second online check did not use 304 cache: %+v", second)
	}
	if current.requests.Load() != 2 {
		t.Fatalf("startup checks = %d, want 2", current.requests.Load())
	}

	// A signed rollback from remote is ignored when the embedded release
	// snapshot is newer than both the network and the cache.
	oldV1 := factory.sign([]byte(catalogV1), catalogV1Generated, catalogV1Published)
	oldServer := newCatalogBundleServer(t, oldV1, `"old-v1"`, "")
	rollback, err := LoadCatalogCached(context.Background(), filepath.Join(t.TempDir(), ".catalog.json"), oldServer.URL(), oldServer.Client())
	if err != nil {
		t.Fatal(err)
	}
	if rollback.Origin != "embedded" || !rollback.Fallback || rollback.Offline || rollback.Site.Books[0].Metadata.Title != "更新后的目录" {
		t.Fatalf("embedded snapshot did not outrank signed rollback: %+v", rollback)
	}

	// A release binary upgraded with a newer embedded snapshot still checks
	// updates: if the server returns 304 for an older cached ETag, the newer
	// embedded snapshot wins instead of regressing to the cache.
	_, v2Factory := useCatalogTestEnv(t, nil)
	v2Fresh := v2Factory.sign([]byte(catalogV2), catalogV2Generated, catalogV2Published)
	v1Fresh := v2Factory.sign([]byte(catalogV1), catalogV1Generated, catalogV1Published)
	cacheV1Path := filepath.Join(t.TempDir(), ".catalog.json")
	v1Server := newCatalogBundleServer(t, v1Fresh, `"cache-v1"`, "")
	if _, err := LoadCatalogCached(context.Background(), cacheV1Path, v1Server.URL(), v1Server.Client()); err != nil {
		t.Fatal(err)
	}
	embeddedReleaseBundle = v2Fresh
	upgraded, err := LoadCatalogCached(context.Background(), cacheV1Path, v1Server.URL(), v1Server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if upgraded.Origin != "embedded" || upgraded.NotModified || upgraded.Updated || upgraded.Fallback ||
		upgraded.Site.Books[0].Metadata.Title != "更新后的目录" {
		t.Fatalf("newer embedded snapshot was not preferred over older cached 304: %+v", upgraded)
	}

	embeddedReleaseBundle = []byte(`{"bad":1}`)
	if result, err := LoadCatalogCached(context.Background(), filepath.Join(t.TempDir(), ".catalog.json"), v1Server.URL(), v1Server.Client()); err == nil || result != nil || !strings.Contains(err.Error(), "内置发布目录快照验签失败") {
		t.Fatalf("corrupt embedded snapshot was accepted: result=%+v err=%v", result, err)
	}
}

func TestLoadCatalogCachedFirstRunNeedsTrustedSourceAndKeyring(t *testing.T) {
	// Release builds embed a real snapshot through a Go overlay. This case
	// exercises a source build without one, so isolate it from that overlay.
	previousEmbedded := embeddedReleaseBundle
	embeddedReleaseBundle = nil
	defer func() { embeddedReleaseBundle = previousEmbedded }()

	cachePath := filepath.Join(t.TempDir(), ".catalog.json")
	dead := newCatalogBundleServer(t, nil, "", "")
	deadURL := dead.URL()
	dead.Close()
	if result, err := LoadCatalogCached(context.Background(), cachePath, deadURL, dead.Client()); err == nil || result != nil || !strings.Contains(err.Error(), "没有内置或本机可验证的目录") {
		t.Fatalf("first offline run without snapshot/cache should fail clearly: result=%+v err=%v", result, err)
	}
	if result, err := LoadCatalogCached(context.Background(), cachePath, "", dead.Client()); err == nil || result != nil || !strings.Contains(err.Error(), "尚未配置课迹目录地址") {
		t.Fatalf("first run without source should explain how to configure: result=%+v err=%v", result, err)
	}
	if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
		t.Fatalf("failed first run left a cache file: %v", err)
	}

	keys, factory := useCatalogTestEnv(t, nil)
	keys.fail = errors.New("keychain unavailable")
	v1 := factory.sign([]byte(catalogV1), catalogV1Generated, catalogV1Published)
	server := newCatalogBundleServer(t, v1, `"v1"`, "")
	if result, err := LoadCatalogCached(context.Background(), cachePath, server.URL(), server.Client()); err == nil || result != nil || !strings.Contains(err.Error(), "钥匙串") {
		t.Fatalf("missing keyring should not degrade to plaintext: result=%+v err=%v", result, err)
	}
	if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
		t.Fatalf("keyring failure left a cache file: %v", err)
	}

	// HTTP is only a loopback development convenience. Real sources need TLS.
	if result, err := LoadCatalogCached(context.Background(), cachePath, "http://example.com/data/catalog.bundle.json", server.Client()); err == nil || result != nil || !strings.Contains(err.Error(), "HTTPS") {
		t.Fatalf("non-loopback HTTP source was accepted: result=%+v err=%v", result, err)
	}
}

func TestCatalogPinRejectsWrongSignerAndTamperedFields(t *testing.T) {
	_, factory := useCatalogTestEnv(t, nil)
	other := newCatalogBundleFactory(t, "test-catalog-key", 0x77)
	wrongKey := other.signWith("test-catalog-key", other.seed, []byte(catalogV1), catalogV1Generated, catalogV1Published)
	server := newCatalogBundleServer(t, wrongKey, `"wrong-signer"`, "")
	if result, err := LoadCatalogCached(context.Background(), filepath.Join(t.TempDir(), ".catalog.json"), server.URL(), server.Client()); err == nil || result != nil || !strings.Contains(err.Error(), "验签失败") {
		t.Fatalf("bundle signed by an unpinned key was accepted: result=%+v err=%v", result, err)
	}

	wrongID := factory.signWith("unknown-key", factory.seed, []byte(catalogV1), catalogV1Generated, catalogV1Published)
	server.set(wrongID, `"wrong-id"`, "")
	if result, err := LoadCatalogCached(context.Background(), filepath.Join(t.TempDir(), ".catalog.json"), server.URL(), server.Client()); err == nil || result != nil || !strings.Contains(err.Error(), "不受信任的密钥") {
		t.Fatalf("bundle with unknown key id was accepted: result=%+v err=%v", result, err)
	}

	valid := factory.sign([]byte(catalogV1), catalogV1Generated, catalogV1Published)
	var fields map[string]any
	if err := json.Unmarshal(valid, &fields); err != nil {
		t.Fatal(err)
	}
	fields["published_at"] = catalogV1Published.Add(time.Second).UTC().Format(time.RFC3339Nano)
	tampered, _ := json.Marshal(fields)
	server.set(tampered, `"tampered"`, "")
	if result, err := LoadCatalogCached(context.Background(), filepath.Join(t.TempDir(), ".catalog.json"), server.URL(), server.Client()); err == nil || result != nil || !strings.Contains(err.Error(), "验签失败") {
		t.Fatalf("tampered signed field was accepted: result=%+v err=%v", result, err)
	}

	keys, err := parseTrustedCatalogKeys(catalogtrust.KeysJSON)
	if err != nil || len(keys["kecang-catalog-v1"]) != ed25519.PublicKeySize {
		t.Fatalf("released pinned trust key is invalid: keys=%v err=%v", keys, err)
	}
}

func TestLoadCatalogLocalPathRequiresSignedBundleAndRefusesRollback(t *testing.T) {
	_, factory := useCatalogTestEnv(t, nil)
	dir := t.TempDir()
	v1 := factory.sign([]byte(catalogV1), catalogV1Generated, catalogV1Published)
	v1Path := filepath.Join(dir, "v1.bundle.json")
	if err := os.WriteFile(v1Path, v1, 0o600); err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(dir, ".catalog.json")
	result, err := LoadCatalogCached(context.Background(), cachePath, v1Path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Origin != "file" || !result.Updated || result.Fallback || result.Offline || result.Site.Books[0].ID != "book-1" {
		t.Fatalf("signed local bundle result wrong: %+v", result)
	}
	if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
		t.Fatalf("local file mode unexpectedly wrote cache: %v", err)
	}

	plainPath := filepath.Join(dir, "catalog.json")
	if err := os.WriteFile(plainPath, []byte(catalogV1), 0o600); err != nil {
		t.Fatal(err)
	}
	if result, err := LoadCatalogCached(context.Background(), cachePath, plainPath, nil); err == nil || result != nil || !strings.Contains(err.Error(), "验签失败") {
		t.Fatalf("unsigned local catalog was accepted: result=%+v err=%v", result, err)
	}

	v2 := factory.sign([]byte(catalogV2), catalogV2Generated, catalogV2Published)
	server := newCatalogBundleServer(t, v2, `"v2"`, "")
	if _, err := LoadCatalogCached(context.Background(), cachePath, server.URL(), server.Client()); err != nil {
		t.Fatal(err)
	}
	if result, err := LoadCatalogCached(context.Background(), cachePath, v1Path, nil); err == nil || result != nil || !strings.Contains(err.Error(), "拒绝回滚") {
		t.Fatalf("older local signed bundle was accepted over newer cache: result=%+v err=%v", result, err)
	}
}
