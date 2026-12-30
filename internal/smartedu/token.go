package smartedu

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/zalando/go-keyring"
)

// Credentials is the decrypted UC login token. Only an AES-256-GCM envelope is
// stored at the hidden path beside the executable. The encryption key lives in
// the operating-system keychain; there is deliberately no plaintext fallback.
type Credentials struct {
	Token   map[string]any `json:"token"`
	DiffMS  int64          `json:"diff_ms"`
	SavedAt string         `json:"saved_at,omitempty"`
}

// AccessToken returns the OAuth bearer-like identifier used in X-ND-AUTH.
func (c *Credentials) AccessToken() string {
	if c == nil {
		return ""
	}
	value, _ := c.Token["access_token"].(string)
	return value
}

// MacKey returns the decrypted HMAC key for X-ND-AUTH.
func (c *Credentials) MacKey() string {
	if c == nil {
		return ""
	}
	value, _ := c.Token["mac_key"].(string)
	return value
}

func (c *Credentials) validate() error {
	if c == nil || c.AccessToken() == "" || c.MacKey() == "" {
		return fmt.Errorf("登录凭据缺少 access_token 或 mac_key")
	}
	return nil
}

const (
	tokenKeyringService = "kecang-textbook-vault"
	tokenKeyringAccount = "credentials-key-v1"
	tokenFileVersion    = 1
	tokenFileAlgorithm  = "AES-256-GCM"
)

// keyStore is the small part of the operating-system keychain we need. Tests
// replace it with an in-memory store; production uses the real OS keychain.
type keyStore interface {
	Get(service, user string) (string, error)
	Set(service, user, secret string) error
}

type systemKeyStore struct{}

func (systemKeyStore) Get(service, user string) (string, error) {
	return keyring.Get(service, user)
}

func (systemKeyStore) Set(service, user, secret string) error {
	return keyring.Set(service, user, secret)
}

var credentialKeyStore keyStore = systemKeyStore{}

// DefaultTokenPath places credentials beside the executable as .token.json.
// The leading dot hides it on Unix-like systems; the content is encrypted.
func DefaultTokenPath() (string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("无法确定程序所在目录: %w", err)
	}
	return filepath.Join(filepath.Dir(executable), ".token.json"), nil
}

type encryptedTokenFile struct {
	Version    int    `json:"version"`
	Algorithm  string `json:"algorithm"`
	Nonce      string `json:"nonce"`
	Ciphertext string `json:"ciphertext"`
}

func decodeTokenKey(encoded string) ([]byte, error) {
	key, err := base64.RawStdEncoding.DecodeString(encoded)
	if err != nil || len(key) != 32 {
		return nil, fmt.Errorf("本机凭据密钥格式无效")
	}
	return key, nil
}

func tokenKey(create bool) ([]byte, error) {
	encoded, err := credentialKeyStore.Get(tokenKeyringService, tokenKeyringAccount)
	if err == nil {
		return decodeTokenKey(encoded)
	}
	if !create {
		return nil, fmt.Errorf("本机系统钥匙串中没有课藏的凭据密钥: %w", err)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("生成本机凭据密钥失败: %w", err)
	}
	encoded = base64.RawStdEncoding.EncodeToString(key)
	if err := credentialKeyStore.Set(tokenKeyringService, tokenKeyringAccount, encoded); err != nil {
		return nil, fmt.Errorf("无法把凭据密钥写入系统钥匙串: %w", err)
	}
	return key, nil
}

// SaveCredentials encrypts the login token before atomically writing it with
// owner-only permissions. The key is kept by the OS keychain.
func SaveCredentials(path string, creds *Credentials) error {
	if err := creds.validate(); err != nil {
		return err
	}
	if path == "" {
		return fmt.Errorf("登录凭据路径为空")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("创建登录凭据目录失败: %w", err)
	}
	plaintext, err := json.Marshal(creds)
	if err != nil {
		return fmt.Errorf("编码登录凭据失败: %w", err)
	}
	key, err := tokenKey(true)
	if err != nil {
		return err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return fmt.Errorf("初始化凭据加密失败: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return fmt.Errorf("初始化凭据加密失败: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return fmt.Errorf("生成凭据加密随机数失败: %w", err)
	}
	sealed := gcm.Seal(nil, nonce, plaintext, []byte(tokenFileAlgorithm))
	data, err := json.MarshalIndent(encryptedTokenFile{
		Version: tokenFileVersion, Algorithm: tokenFileAlgorithm,
		Nonce:      base64.RawStdEncoding.EncodeToString(nonce),
		Ciphertext: base64.RawStdEncoding.EncodeToString(sealed),
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("编码加密凭据失败: %w", err)
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".token-*.tmp")
	if err != nil {
		return fmt.Errorf("创建登录凭据临时文件失败: %w", err)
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
		return fmt.Errorf("设置登录凭据权限失败: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("写入登录凭据失败: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("同步登录凭据失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("关闭登录凭据失败: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("保存登录凭据失败: %w", err)
	}
	keep = true
	return nil
}

// LoadCredentials decrypts and validates the token created by the QR login.
func LoadCredentials(path string) (*Credentials, error) {
	if path == "" {
		return nil, fmt.Errorf("登录凭据路径为空")
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("读取登录凭据失败: %w", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("登录凭据文件权限过于宽松，请执行 chmod 600 %s", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取登录凭据失败: %w", err)
	}
	var envelope encryptedTokenFile
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, fmt.Errorf("登录凭据文件格式无效")
	}
	if envelope.Version != tokenFileVersion || envelope.Algorithm != tokenFileAlgorithm {
		return nil, fmt.Errorf("不支持的登录凭据格式，请重新扫码登录")
	}
	key, err := tokenKey(false)
	if err != nil {
		return nil, err
	}
	nonce, err := base64.RawStdEncoding.DecodeString(envelope.Nonce)
	if err != nil || len(nonce) == 0 {
		return nil, fmt.Errorf("登录凭据加密参数无效")
	}
	sealed, err := base64.RawStdEncoding.DecodeString(envelope.Ciphertext)
	if err != nil {
		return nil, fmt.Errorf("登录凭据密文无效")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("初始化凭据解密失败: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil || len(nonce) != gcm.NonceSize() {
		return nil, fmt.Errorf("登录凭据加密参数无效")
	}
	plaintext, err := gcm.Open(nil, nonce, sealed, []byte(tokenFileAlgorithm))
	if err != nil {
		return nil, fmt.Errorf("登录凭据无法解密，请重新扫码登录")
	}
	var creds Credentials
	if err := json.Unmarshal(plaintext, &creds); err != nil {
		return nil, fmt.Errorf("登录凭据文件格式无效")
	}
	if err := creds.validate(); err != nil {
		return nil, err
	}
	return &creds, nil
}

// SignRequest adds the official X-ND-AUTH MAC header. The access token and
// mac_key are never logged here.
func (c *Credentials) SignRequest(req *http.Request, now time.Time) error {
	header, err := c.AuthorizationHeader(req, now)
	if err != nil {
		return err
	}
	req.Header.Set("X-ND-AUTH", header)
	return nil
}

// AuthorizationHeader creates the standard UC MAC authorization value. It is
// used by the UC account API; download hosts use the equivalent X-ND-AUTH
// header set by SignRequest.
func (c *Credentials) AuthorizationHeader(req *http.Request, now time.Time) (string, error) {
	if err := c.validate(); err != nil {
		return "", err
	}
	if req == nil || req.URL == nil {
		return "", fmt.Errorf("无法为空的请求签名")
	}
	const alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	randomPart := make([]byte, 8)
	for i := range randomPart {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			return "", fmt.Errorf("生成签名随机数失败: %w", err)
		}
		randomPart[i] = alphabet[n.Int64()]
	}
	nonce := strconv.FormatInt(now.UnixMilli()+c.DiffMS, 10) + ":" + string(randomPart)
	authority := req.URL.Hostname()
	port := req.URL.Port()
	if port != "" && !((req.URL.Scheme == "http" && port == "80") || (req.URL.Scheme == "https" && port == "443")) {
		authority += ":" + port
	}
	relative := req.URL.EscapedPath()
	if relative == "" {
		relative = "/"
	}
	if req.URL.RawQuery != "" {
		relative += "?" + req.URL.RawQuery
	}
	signingText := nonce + "\n" + strings.ToUpper(req.Method) + "\n" + relative + "\n" + authority + "\n"
	mac := hmac.New(sha256.New, []byte(c.MacKey()))
	_, _ = io.WriteString(mac, signingText)
	signature := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	return fmt.Sprintf(`MAC id="%s",nonce="%s",mac="%s"`, c.AccessToken(), nonce, signature), nil
}

// redactURL removes query values, used only in error messages.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "官方文件地址"
	}
	u.RawQuery = ""
	u.Fragment = ""
	u.User = nil
	return u.String()
}
