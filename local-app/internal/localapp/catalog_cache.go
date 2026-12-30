package localapp

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/zalando/go-keyring"
)

// CatalogLoadResult describes which verified 课迹 catalogue was selected on a
// startup. Every startup checks the network; built-in release snapshots and
// encrypted local caches are only fallbacks after signature verification.
type CatalogLoadResult struct {
	Site         *Site
	URL          string
	ETag         string
	LastModified string
	FetchedAt    string
	// SHA256 is the SHA-256 of the exact catalogue JSON bytes (catalog.json).
	SHA256       string
	BundleSHA256 string
	Updated      bool
	NotModified  bool
	Offline      bool
	Fallback     bool
	// Origin is one of remote, cache, embedded, file.
	Origin string
	Notice string
}

const (
	catalogKeyringService = "kecang-textbook-vault"
	catalogKeyringAccount = "catalog-key-v1"
	catalogCacheVersion   = 2
	catalogCacheAlgorithm = "AES-256-GCM"
	catalogCacheAAD       = "kecang-catalog-cache:v2"
)

// cachedCatalog keeps the complete signed bundle (not merely decrypted JSON),
// so every reuse re-checks both AES-GCM authentication and the publisher's
// Ed25519 signature, digest and structure.
type cachedCatalog struct {
	URL          string `json:"url"`
	ETag         string `json:"etag,omitempty"`
	LastModified string `json:"last_modified,omitempty"`
	FetchedAt    string `json:"fetched_at"`
	BundleSHA256 string `json:"bundle_sha256"`
	Bundle       []byte `json:"bundle"`
}

type encryptedPayload struct {
	Version    int    `json:"version"`
	Algorithm  string `json:"algorithm"`
	Nonce      string `json:"nonce"`
	Ciphertext string `json:"ciphertext"`
}

type catalogKeyStore interface {
	Get(service, user string) (string, error)
	Set(service, user, secret string) error
}

type catalogSystemKeyStore struct{}

func (catalogSystemKeyStore) Get(service, user string) (string, error) {
	return keyring.Get(service, user)
}

func (catalogSystemKeyStore) Set(service, user, secret string) error {
	return keyring.Set(service, user, secret)
}

// Tests replace this with an in-memory key store. Production uses the same OS
// keychain service as login credentials, but a separate random key.
var catalogKeys catalogKeyStore = catalogSystemKeyStore{}

// DefaultCatalogCachePath keeps encrypted verified metadata beside the binary in
// the same hidden local-store location as the login credentials.
func DefaultCatalogCachePath() (string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("无法确定程序所在目录: %w", err)
	}
	return filepath.Join(filepath.Dir(executable), ".catalog.json"), nil
}

func decodeCatalogKey(encoded string) ([]byte, error) {
	key, err := base64.RawStdEncoding.DecodeString(encoded)
	if err != nil || len(key) != 32 {
		return nil, errors.New("本机目录缓存密钥格式无效")
	}
	return key, nil
}

func catalogKey(create bool) ([]byte, error) {
	encoded, err := catalogKeys.Get(catalogKeyringService, catalogKeyringAccount)
	if err == nil {
		return decodeCatalogKey(encoded)
	}
	if !create {
		return nil, fmt.Errorf("本机系统钥匙串中没有课藏的目录缓存密钥: %w", err)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("生成本机目录缓存密钥失败: %w", err)
	}
	encoded = base64.RawStdEncoding.EncodeToString(key)
	if err := catalogKeys.Set(catalogKeyringService, catalogKeyringAccount, encoded); err != nil {
		return nil, fmt.Errorf("无法把目录缓存密钥写入系统钥匙串: %w", err)
	}
	return key, nil
}

func hashCatalog(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func sealCachedCatalog(entry cachedCatalog) ([]byte, error) {
	plaintext, err := json.Marshal(entry)
	if err != nil {
		return nil, fmt.Errorf("编码课迹目录缓存失败: %w", err)
	}
	key, err := catalogKey(true)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("初始化目录缓存加密失败: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("初始化目录缓存加密失败: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("生成目录缓存加密随机数失败: %w", err)
	}
	sealed := gcm.Seal(nil, nonce, plaintext, []byte(catalogCacheAAD))
	data, err := json.MarshalIndent(encryptedPayload{
		Version:    catalogCacheVersion,
		Algorithm:  catalogCacheAlgorithm,
		Nonce:      base64.RawStdEncoding.EncodeToString(nonce),
		Ciphertext: base64.RawStdEncoding.EncodeToString(sealed),
	}, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("编码课迹目录缓存失败: %w", err)
	}
	return append(data, '\n'), nil
}

func openCachedCatalog(data []byte) (cachedCatalog, error) {
	var empty cachedCatalog
	var envelope encryptedPayload
	if err := json.Unmarshal(data, &envelope); err != nil {
		return empty, errors.New("课迹目录缓存文件格式无效")
	}
	if envelope.Version != catalogCacheVersion || envelope.Algorithm != catalogCacheAlgorithm {
		return empty, errors.New("不支持的课迹目录缓存格式（旧版缓存会在联网后自动替换）")
	}
	key, err := catalogKey(false)
	if err != nil {
		return empty, err
	}
	nonce, err := base64.RawStdEncoding.DecodeString(envelope.Nonce)
	if err != nil || len(nonce) == 0 {
		return empty, errors.New("课迹目录缓存加密参数无效")
	}
	sealed, err := base64.RawStdEncoding.DecodeString(envelope.Ciphertext)
	if err != nil {
		return empty, errors.New("课迹目录缓存密文无效")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return empty, errors.New("初始化目录缓存解密失败")
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil || len(nonce) != gcm.NonceSize() {
		return empty, errors.New("课迹目录缓存加密参数无效")
	}
	plaintext, err := gcm.Open(nil, nonce, sealed, []byte(catalogCacheAAD))
	if err != nil {
		return empty, errors.New("课迹目录缓存无法解密或已被改动")
	}
	var entry cachedCatalog
	if err := json.Unmarshal(plaintext, &entry); err != nil {
		return empty, errors.New("课迹目录缓存内容格式无效")
	}
	if strings.TrimSpace(entry.URL) == "" || len(entry.Bundle) == 0 || strings.TrimSpace(entry.FetchedAt) == "" {
		return empty, errors.New("课迹目录缓存缺少必要字段")
	}
	if entry.BundleSHA256 == "" || !strings.EqualFold(entry.BundleSHA256, hashCatalog(entry.Bundle)) {
		return empty, errors.New("课迹目录缓存密文内容与原始签名包 SHA-256 不匹配")
	}
	return entry, nil
}

func readCatalogCache(path string) (*cachedCatalog, *VerifiedCatalog, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil, errors.New("课迹目录缓存路径为空")
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("读取课迹目录缓存失败: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, nil, errors.New("课迹目录缓存不是普通文件")
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return nil, nil, fmt.Errorf("课迹目录缓存权限过于宽松，请执行 chmod 600 %s", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("读取课迹目录缓存失败: %w", err)
	}
	entry, err := openCachedCatalog(data)
	if err != nil {
		return nil, nil, err
	}
	verified, err := VerifyCatalogBundle(entry.Bundle)
	if err != nil {
		return nil, nil, fmt.Errorf("课迹目录缓存签名校验失败: %w", err)
	}
	return &entry, verified, nil
}

func writeCatalogCache(path string, entry cachedCatalog) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("课迹目录缓存路径为空")
	}
	data, err := sealCachedCatalog(entry)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("创建课迹目录缓存目录失败: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".catalog-*.tmp")
	if err != nil {
		return fmt.Errorf("创建课迹目录缓存临时文件失败: %w", err)
	}
	tmpPath := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("设置课迹目录缓存权限失败: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("写入课迹目录缓存失败: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("同步课迹目录缓存失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("关闭课迹目录缓存失败: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("保存课迹目录缓存失败: %w", err)
	}
	keep = true
	return nil
}

func validateRemoteCatalogURL(source string) (*url.URL, error) {
	parsed, err := url.Parse(source)
	if err != nil || parsed.Host == "" {
		return nil, errors.New("课迹目录地址无效")
	}
	if parsed.User != nil {
		return nil, errors.New("课迹目录地址不能包含用户名或密码")
	}
	if parsed.Fragment != "" {
		return nil, errors.New("课迹目录地址不能包含片段")
	}
	switch parsed.Scheme {
	case "https":
		return parsed, nil
	case "http":
		host := parsed.Hostname()
		if strings.EqualFold(host, "localhost") || (net.ParseIP(host) != nil && net.ParseIP(host).IsLoopback()) {
			return parsed, nil
		}
	}
	return nil, errors.New("课迹目录必须使用 HTTPS（仅本机回环地址允许 HTTP 便于开发）")
}

func isRemoteCatalogSource(source string) bool {
	parsed, err := url.Parse(source)
	return err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https")
}

func readLocalSignedBundle(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("读取本地课迹签名包失败: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("本地课迹目录必须是签名包文件")
	}
	if info.Size() > maxCatalogBundleBytes {
		return nil, errors.New("本地课迹目录超过 96 MiB 上限")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("读取本地课迹签名包失败: %w", err)
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, maxCatalogBundleBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取本地课迹签名包失败: %w", err)
	}
	if len(raw) > maxCatalogBundleBytes {
		return nil, errors.New("本地课迹目录超过 96 MiB 上限")
	}
	return raw, nil
}

func localCatalogFallback(source string, embedded, cached *VerifiedCatalog, cacheEntry *cachedCatalog, reason error, offline bool) (*CatalogLoadResult, error) {
	chosen, err := newestTrustedCatalog(cached, embedded)
	if err != nil {
		return nil, err
	}
	if chosen == nil {
		if offline {
			return nil, fmt.Errorf("获取课迹目录失败（%v），且没有内置或本机可验证的目录: %w", reason, reason)
		}
		return nil, fmt.Errorf("在线课迹目录不可用（%v），且没有内置或本机可验证的目录", reason)
	}
	result := &CatalogLoadResult{
		Site: chosen.Site, URL: source, SHA256: chosen.CatalogSHA256, BundleSHA256: chosen.BundleSHA256,
		Fallback: true, Offline: offline,
		Origin: "embedded",
		Notice: fmt.Sprintf("在线目录不可用（%v），已使用发布时内置的已验签快照", reason),
	}
	if chosen == cached && cacheEntry != nil {
		result.Origin = "cache"
		result.URL = cacheEntry.URL
		result.ETag = cacheEntry.ETag
		result.LastModified = cacheEntry.LastModified
		result.FetchedAt = cacheEntry.FetchedAt
		result.Notice = fmt.Sprintf("在线目录不可用（%v），已使用本机认证加密的已验签缓存", reason)
	}
	return result, nil
}

// LoadCatalogCached verifies and selects the newest trusted catalogue:
// 1. the embedded release snapshot, if this is a release binary;
// 2. the encrypted local cache, re-verified against the pinned public key;
// 3. a signed bundle fetched over HTTPS on every startup.
// A signed remote rollback is rejected. The cache only stores signatures that
// verified; cache writes are AES-256-GCM encrypted with an OS-keychain key.
func LoadCatalogCached(ctx context.Context, cachePath, source string, client *http.Client) (*CatalogLoadResult, error) {
	source = strings.TrimSpace(source)
	embedded, err := loadEmbeddedReleaseCatalog()
	if err != nil {
		return nil, err
	}
	cacheEntry, cached, cacheErr := readCatalogCache(cachePath)
	cacheMissing := errors.Is(cacheErr, os.ErrNotExist)
	if cacheErr != nil {
		cacheEntry = nil
		cached = nil
	}
	baseline, err := newestTrustedCatalog(cached, embedded)
	if err != nil {
		return nil, err
	}

	if source == "" {
		if cacheEntry != nil {
			source = cacheEntry.URL
		} else if embedded != nil {
			return nil, errors.New("缺少在线更新地址：请用 -catalog 指向课迹签名包 URL 后再启动")
		} else if cacheErr != nil && !cacheMissing {
			return nil, fmt.Errorf("本地课迹目录缓存不可用（%v）；请用 -catalog 指定课迹签名包地址重新获取", cacheErr)
		} else {
			return nil, errors.New("尚未配置课迹目录地址：请用 -catalog 指定课迹签名包 URL（发布版会自动写入 Pages 地址）")
		}
	}

	if !isRemoteCatalogSource(source) {
		raw, err := readLocalSignedBundle(source)
		if err != nil {
			return nil, err
		}
		verified, err := VerifyCatalogBundle(raw)
		if err != nil {
			return nil, fmt.Errorf("本地课迹目录验签失败: %w", err)
		}
		cmp, err := compareTrustedCatalog(verified, baseline)
		if err != nil {
			return nil, err
		}
		if cmp < 0 {
			return nil, errors.New("本地课迹目录的发布时间早于本机已信任的版本，已拒绝回滚")
		}
		return &CatalogLoadResult{
			Site: verified.Site, URL: source, SHA256: verified.CatalogSHA256, BundleSHA256: verified.BundleSHA256,
			Updated: cmp > 0, Origin: "file", FetchedAt: verified.PublishedAtRaw,
		}, nil
	}
	if _, err := validateRemoteCatalogURL(source); err != nil {
		return nil, err
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return nil, fmt.Errorf("课迹目录地址无效: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "kecang-textbook-vault")
	conditional := cacheEntry != nil && cached != nil && cacheEntry.URL == source
	if conditional {
		if cacheEntry.ETag != "" {
			req.Header.Set("If-None-Match", cacheEntry.ETag)
		}
		if cacheEntry.LastModified != "" {
			req.Header.Set("If-Modified-Since", cacheEntry.LastModified)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return localCatalogFallback(source, embedded, cached, cacheEntry, err, true)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		if !conditional {
			return nil, errors.New("课迹目录返回 HTTP 304，但本机没有同源可验证缓存")
		}
		chosen := cached
		origin := "cache"
		notModified := true
		if cmp, err := compareTrustedCatalog(embedded, cached); err != nil {
			return nil, err
		} else if cmp > 0 {
			chosen = embedded
			origin = "embedded"
			notModified = false
		}
		result := &CatalogLoadResult{
			Site: chosen.Site, URL: source, SHA256: chosen.CatalogSHA256, BundleSHA256: chosen.BundleSHA256,
			Origin: origin, NotModified: notModified,
		}
		if chosen == cached {
			result.ETag = cacheEntry.ETag
			result.LastModified = cacheEntry.LastModified
			result.FetchedAt = cacheEntry.FetchedAt
		} else {
			result.Notice = "发布时内置的已验签快照比在线目录更新，继续使用内置版本"
		}
		return result, nil
	}
	if resp.StatusCode != http.StatusOK {
		return localCatalogFallback(source, embedded, cached, cacheEntry, fmt.Errorf("HTTP %d", resp.StatusCode), false)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalogBundleBytes+1))
	if err != nil {
		return localCatalogFallback(source, embedded, cached, cacheEntry, err, true)
	}
	if len(raw) > maxCatalogBundleBytes {
		return localCatalogFallback(source, embedded, cached, cacheEntry, errors.New("目录签名包超过 96 MiB 上限"), false)
	}
	remote, err := VerifyCatalogBundle(raw)
	if err != nil {
		return localCatalogFallback(source, embedded, cached, cacheEntry, fmt.Errorf("在线目录验签失败: %w", err), false)
	}
	cmp, err := compareTrustedCatalog(remote, baseline)
	if err != nil {
		return localCatalogFallback(source, embedded, cached, cacheEntry, err, false)
	}
	if cmp < 0 {
		return localCatalogFallback(source, embedded, cached, cacheEntry, errors.New("远端目录发布时间早于本机可信版本，已拒绝回滚"), false)
	}
	etag := resp.Header.Get("ETag")
	lastModified := resp.Header.Get("Last-Modified")
	fetchedAt := time.Now().UTC().Format(time.RFC3339)
	entry := cachedCatalog{
		URL: source, ETag: etag, LastModified: lastModified, FetchedAt: fetchedAt,
		BundleSHA256: remote.BundleSHA256, Bundle: raw,
	}
	if err := writeCatalogCache(cachePath, entry); err != nil {
		return nil, fmt.Errorf("课迹目录已验签，但无法保存加密缓存: %w", err)
	}
	return &CatalogLoadResult{
		Site: remote.Site, URL: source, ETag: etag, LastModified: lastModified, FetchedAt: fetchedAt,
		SHA256: remote.CatalogSHA256, BundleSHA256: remote.BundleSHA256,
		Updated: cmp > 0, Origin: "remote",
	}, nil
}
