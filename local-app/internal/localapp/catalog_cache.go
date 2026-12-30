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
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/zalando/go-keyring"
)

// CatalogLoadResult describes where a 课迹 catalogue came from. Every normal
// startup performs one conditional request; offline fallback is allowed only
// after the same-origin cache has passed decryption and SHA-256 verification.
type CatalogLoadResult struct {
	Site         *Site
	URL          string
	ETag         string
	LastModified string
	FetchedAt    string
	SHA256       string
	Updated      bool
	NotModified  bool
	Offline      bool
}

type cachedCatalog struct {
	URL          string `json:"url"`
	ETag         string `json:"etag,omitempty"`
	LastModified string `json:"last_modified,omitempty"`
	FetchedAt    string `json:"fetched_at"`
	SHA256       string `json:"sha256"`
	// []byte is stored as base64 in the inner JSON. Keeping bytes (rather than
	// json.RawMessage) preserves the exact upstream whitespace, so the stored
	// SHA-256 continues to testify to the original file byte-for-byte.
	Catalog []byte `json:"catalog"`
}

const (
	catalogKeyringService = "kecang-textbook-vault"
	catalogKeyringAccount = "catalog-key-v1"
	catalogCacheVersion   = 1
	catalogCacheAlgorithm = "AES-256-GCM"
	catalogCacheAAD       = "kecang-catalog-cache:v1"
)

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

// DefaultCatalogCachePath keeps encrypted public metadata beside the binary in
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

type encryptedPayload struct {
	Version    int    `json:"version"`
	Algorithm  string `json:"algorithm"`
	Nonce      string `json:"nonce"`
	Ciphertext string `json:"ciphertext"`
}

func openCachedCatalog(data []byte) (cachedCatalog, error) {
	var empty cachedCatalog
	var envelope encryptedPayload
	if err := json.Unmarshal(data, &envelope); err != nil {
		return empty, errors.New("课迹目录缓存文件格式无效")
	}
	if envelope.Version != catalogCacheVersion || envelope.Algorithm != catalogCacheAlgorithm {
		return empty, errors.New("不支持的课迹目录缓存格式")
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
	if entry.URL == "" || entry.Catalog == nil || len(entry.Catalog) == 0 {
		return empty, errors.New("课迹目录缓存缺少必要字段")
	}
	if entry.SHA256 == "" || !strings.EqualFold(entry.SHA256, hashCatalog(entry.Catalog)) {
		return empty, errors.New("课迹目录缓存内容与原始 SHA-256 不匹配")
	}
	return entry, nil
}

func readCatalogCache(path string) (*cachedCatalog, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("课迹目录缓存路径为空")
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("读取课迹目录缓存失败: %w", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("课迹目录缓存权限过于宽松，请执行 chmod 600 %s", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取课迹目录缓存失败: %w", err)
	}
	entry, err := openCachedCatalog(data)
	if err != nil {
		return nil, err
	}
	return &entry, nil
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

func isRemoteCatalogSource(source string) bool {
	return strings.HasPrefix(source, "https://") || strings.HasPrefix(source, "http://")
}

// LoadCatalogCached checks the public 课迹 catalogue on every startup. A valid
// same-origin encrypted cache is reused on HTTP 304 or when the network is
// unavailable; otherwise fetched bytes are structurally validated, hashed, and
// atomically saved as a new AES-256-GCM envelope. There is no embedded fallback.
func LoadCatalogCached(ctx context.Context, cachePath, source string, client *http.Client) (*CatalogLoadResult, error) {
	source = strings.TrimSpace(source)
	var cached *cachedCatalog
	var cacheErr error
	cached, cacheErr = readCatalogCache(cachePath)
	cacheExists := cacheErr == nil
	cacheMissing := errors.Is(cacheErr, os.ErrNotExist)

	if source == "" {
		if !cacheExists {
			if cacheErr != nil && !cacheMissing {
				return nil, fmt.Errorf("本地课迹目录缓存不可用（%v）；请用 -catalog 指定课迹地址重新获取", cacheErr)
			}
			return nil, errors.New("尚未配置课迹目录地址：请用 -catalog 指定课迹目录 URL（发布版会自动写入 Pages 地址）")
		}
		source = cached.URL
	}
	if !isRemoteCatalogSource(source) {
		site, err := LoadCatalog(ctx, source, client)
		if err != nil {
			return nil, err
		}
		return &CatalogLoadResult{Site: site, URL: source, Updated: true}, nil
	}

	sameOrigin := cacheExists && cached.URL == source
	if !sameOrigin {
		cached = nil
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
	if cached != nil {
		if cached.ETag != "" {
			req.Header.Set("If-None-Match", cached.ETag)
		}
		if cached.LastModified != "" {
			req.Header.Set("If-Modified-Since", cached.LastModified)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		if cached != nil {
			site, parseErr := ParseCatalog(cached.Catalog)
			if parseErr != nil {
				return nil, fmt.Errorf("获取课迹目录失败（%v），本地缓存也无法解析（%v）", err, parseErr)
			}
			return &CatalogLoadResult{
				Site: site, URL: cached.URL, ETag: cached.ETag, LastModified: cached.LastModified,
				FetchedAt: cached.FetchedAt, SHA256: cached.SHA256, Offline: true,
			}, nil
		}
		if cacheErr != nil && !cacheMissing {
			return nil, fmt.Errorf("获取课迹目录失败（%v），本地缓存也不可用（%v）", err, cacheErr)
		}
		return nil, fmt.Errorf("获取课迹目录失败，且没有可验证的本地缓存: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		if cached == nil {
			return nil, errors.New("课迹目录返回 HTTP 304，但本地没有同源有效缓存")
		}
		site, err := ParseCatalog(cached.Catalog)
		if err != nil {
			return nil, fmt.Errorf("本地课迹目录缓存无法解析: %w", err)
		}
		return &CatalogLoadResult{
			Site: site, URL: cached.URL, ETag: cached.ETag, LastModified: cached.LastModified,
			FetchedAt: cached.FetchedAt, SHA256: cached.SHA256, NotModified: true,
		}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("获取课迹目录失败: HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalogBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取课迹目录失败: %w", err)
	}
	if len(raw) > maxCatalogBytes {
		return nil, errors.New("课迹目录超过 64 MiB 上限")
	}
	site, err := ParseCatalog(raw)
	if err != nil {
		return nil, err
	}
	sha := hashCatalog(raw)
	etag := resp.Header.Get("ETag")
	lastModified := resp.Header.Get("Last-Modified")
	sameContent := cached != nil && sha == cached.SHA256
	updated := !sameContent
	fetchedAt := time.Now().UTC().Format(time.RFC3339)
	if !sameContent || etag != cached.ETag || lastModified != cached.LastModified {
		if err := writeCatalogCache(cachePath, cachedCatalog{
			URL: source, ETag: etag, LastModified: lastModified,
			FetchedAt: fetchedAt, SHA256: sha, Catalog: raw,
		}); err != nil {
			return nil, fmt.Errorf("课迹目录已获取，但无法保存加密缓存: %w", err)
		}
	} else if cached != nil {
		fetchedAt = cached.FetchedAt
	}
	return &CatalogLoadResult{
		Site: site, URL: source, ETag: etag, LastModified: lastModified,
		FetchedAt: fetchedAt, SHA256: sha, Updated: updated,
	}, nil
}
