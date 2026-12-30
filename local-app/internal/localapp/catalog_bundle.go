package localapp

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"textbook-sync/local-app/catalogtrust"
	"textbook-sync/local-app/releasesnapshot"
)

const (
	catalogBundleSchemaVersion = 1
	catalogBundleDomain        = "kecang-catalog-bundle:v1"
	maxCatalogBundleBytes      = 96 << 20
	releaseSnapshotPlaceholder = "{}"
)

// catalogBundleWire is the signed hand-off produced by 课迹. Every field except
// signature is covered by the Ed25519 signature. The catalogue is base64 so
// whitespace in the original JSON is preserved exactly.
type catalogBundleWire struct {
	SchemaVersion      int    `json:"schema_version"`
	KeyID              string `json:"key_id"`
	PublishedAt        string `json:"published_at"`
	CatalogGeneratedAt string `json:"catalog_generated_at"`
	CatalogSHA256      string `json:"catalog_sha256"`
	CatalogSize        int    `json:"catalog_size"`
	CatalogBase64      string `json:"catalog_base64"`
	Signature          string `json:"signature"`
}

type trustedCatalogKeysWire struct {
	SchemaVersion int               `json:"schema_version"`
	Keys          map[string]string `json:"keys"`
}

// VerifiedCatalog is a catalogue whose signature, key id, timestamps, size,
// SHA-256 and JSON structure have all been checked locally.
type VerifiedCatalog struct {
	Site               *Site
	CatalogBytes       []byte
	BundleBytes        []byte
	KeyID              string
	PublishedAt        time.Time
	PublishedAtRaw     string
	CatalogGeneratedAt string
	CatalogSHA256      string
	BundleSHA256       string
}

// Test hooks. Production uses the public key and signed snapshot compiled
// into this binary; neither can be supplied or changed by a network server.
var (
	embeddedTrustKeysJSON = catalogtrust.KeysJSON
	embeddedReleaseBundle = releasesnapshot.CatalogBundle
)

func catalogBundleSigningMessage(keyID, publishedAt, catalogGeneratedAt, catalogSHA256 string, catalogSize int) []byte {
	return []byte(fmt.Sprintf("%s\n%s\n%s\n%s\n%s\n%d",
		catalogBundleDomain, keyID, publishedAt, catalogGeneratedAt, catalogSHA256, catalogSize))
}

func parseTrustedCatalogKeys(raw []byte) (map[string]ed25519.PublicKey, error) {
	var wire trustedCatalogKeysWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, errors.New("内置的课迹目录信任公钥格式无效")
	}
	if wire.SchemaVersion != 1 || len(wire.Keys) == 0 {
		return nil, errors.New("内置的课迹目录信任公钥版本不受支持")
	}
	keys := make(map[string]ed25519.PublicKey, len(wire.Keys))
	for id, encoded := range wire.Keys {
		if strings.TrimSpace(id) == "" || strings.TrimSpace(id) != id {
			return nil, errors.New("内置的课迹目录信任公钥 ID 无效")
		}
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(decoded) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("内置的课迹目录信任公钥 %q 无效", id)
		}
		keys[id] = ed25519.PublicKey(decoded)
	}
	return keys, nil
}

func verifyCatalogBundleWithKeys(raw []byte, keys map[string]ed25519.PublicKey) (*VerifiedCatalog, error) {
	if len(raw) == 0 {
		return nil, errors.New("目录签名包为空")
	}
	if len(raw) > maxCatalogBundleBytes {
		return nil, errors.New("目录签名包超过 96 MiB 上限")
	}
	var bundle catalogBundleWire
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&bundle); err != nil {
		return nil, fmt.Errorf("目录签名包格式无效: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, errors.New("目录签名包包含多余内容")
	}
	if bundle.SchemaVersion != catalogBundleSchemaVersion {
		return nil, fmt.Errorf("不支持的目录签名包版本 %d", bundle.SchemaVersion)
	}
	publicKey, ok := keys[bundle.KeyID]
	if !ok {
		return nil, fmt.Errorf("目录签名使用了不受信任的密钥 ID %q", bundle.KeyID)
	}
	signature, err := base64.StdEncoding.DecodeString(bundle.Signature)
	if err != nil || len(signature) != ed25519.SignatureSize {
		return nil, errors.New("目录签名格式无效")
	}
	message := catalogBundleSigningMessage(bundle.KeyID, bundle.PublishedAt, bundle.CatalogGeneratedAt, bundle.CatalogSHA256, bundle.CatalogSize)
	if !ed25519.Verify(publicKey, message, signature) {
		return nil, errors.New("目录签名校验失败：文件并非由课迹发布者签发，或内容已被改动")
	}
	publishedAt, err := time.Parse(time.RFC3339Nano, bundle.PublishedAt)
	if err != nil {
		return nil, errors.New("目录签名包的发布时间无效")
	}
	if _, err := time.Parse(time.RFC3339Nano, bundle.CatalogGeneratedAt); err != nil {
		return nil, errors.New("目录签名包的目录生成时间无效")
	}
	if bundle.CatalogSize <= 0 || bundle.CatalogSize > maxCatalogBytes {
		return nil, errors.New("目录签名包声明的目录大小无效")
	}
	catalog, err := base64.StdEncoding.DecodeString(bundle.CatalogBase64)
	if err != nil || len(catalog) != bundle.CatalogSize {
		return nil, errors.New("目录签名包内的目录原文长度与签名声明不符")
	}
	sum := sha256.Sum256(catalog)
	digest := hex.EncodeToString(sum[:])
	if len(bundle.CatalogSHA256) != 64 || !strings.EqualFold(bundle.CatalogSHA256, digest) {
		return nil, errors.New("目录原文 SHA-256 与签名声明不符")
	}
	site, err := ParseCatalog(catalog)
	if err != nil {
		return nil, err
	}
	if site.GeneratedAt != bundle.CatalogGeneratedAt {
		return nil, errors.New("目录生成时间与签名声明不符")
	}
	bundleSum := sha256.Sum256(raw)
	return &VerifiedCatalog{
		Site:               site,
		CatalogBytes:       catalog,
		BundleBytes:        append([]byte(nil), raw...),
		KeyID:              bundle.KeyID,
		PublishedAt:        publishedAt,
		PublishedAtRaw:     bundle.PublishedAt,
		CatalogGeneratedAt: bundle.CatalogGeneratedAt,
		CatalogSHA256:      digest,
		BundleSHA256:       hex.EncodeToString(bundleSum[:]),
	}, nil
}

// VerifyCatalogBundle verifies raw against the public keys compiled into this
// binary. It is also used by the release workflow before injecting a snapshot.
func VerifyCatalogBundle(raw []byte) (*VerifiedCatalog, error) {
	keys, err := parseTrustedCatalogKeys(embeddedTrustKeysJSON)
	if err != nil {
		return nil, err
	}
	return verifyCatalogBundleWithKeys(raw, keys)
}

func verifyWithKeys(raw []byte, keysJSON []byte) (*VerifiedCatalog, error) {
	keys, err := parseTrustedCatalogKeys(keysJSON)
	if err != nil {
		return nil, err
	}
	return verifyCatalogBundleWithKeys(raw, keys)
}

func loadEmbeddedReleaseCatalog() (*VerifiedCatalog, error) {
	raw := []byte(strings.TrimSpace(string(embeddedReleaseBundle)))
	if len(raw) == 0 || string(raw) == releaseSnapshotPlaceholder {
		return nil, nil
	}
	verified, err := VerifyCatalogBundle(raw)
	if err != nil {
		return nil, fmt.Errorf("内置发布目录快照验签失败: %w", err)
	}
	return verified, nil
}

func compareTrustedCatalog(a, b *VerifiedCatalog) (int, error) {
	if a == nil || b == nil {
		if a == nil && b == nil {
			return 0, nil
		}
		if a == nil {
			return -1, nil
		}
		return 1, nil
	}
	if a.PublishedAt.Before(b.PublishedAt) {
		return -1, nil
	}
	if a.PublishedAt.After(b.PublishedAt) {
		return 1, nil
	}
	if a.CatalogSHA256 != b.CatalogSHA256 {
		return 0, errors.New("检测到同一发布时刻却内容不同的两个已签名目录，已拒绝使用")
	}
	return 0, nil
}

func newestTrustedCatalog(a, b *VerifiedCatalog) (*VerifiedCatalog, error) {
	cmp, err := compareTrustedCatalog(a, b)
	if err != nil {
		return nil, err
	}
	if cmp < 0 {
		return b, nil
	}
	return a, nil
}
