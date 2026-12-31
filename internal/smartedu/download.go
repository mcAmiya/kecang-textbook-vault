package smartedu

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const downloadUserAgent = "kecang-textbook-vault/1.0"

var contentRangePattern = regexp.MustCompile(`^bytes (\d+)-(\d+)/(\d+)$`)
var officialMirrorHostPattern = regexp.MustCompile(`^r([123])-ndr(?:-private)?\.ykt\.cbern\.com\.cn$`)

// DownloadResult describes a verified local PDF retrieval.
type DownloadResult struct {
	Path          string
	Bytes         int64
	SHA256        string
	Authenticated bool
}

type downloadStatusError struct {
	Status int
	URL    string
	Body   string
}

func (e *downloadStatusError) Error() string {
	body := strings.Join(strings.Fields(e.Body), " ")
	if len(body) > 160 {
		body = body[:160] + "..."
	}
	if body != "" {
		return fmt.Sprintf("下载官方文件失败: HTTP %d (%s)", e.Status, body)
	}
	return fmt.Sprintf("下载官方文件失败: HTTP %d", e.Status)
}

func defaultDownloadHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 60 * time.Second
	return &http.Client{Transport: transport}
}

// Download fetches one official PDF on demand. It first tries the supplied
// public URL anonymously; if the object requires login, it converts the asset
// host to its -private variant and uses the saved UC token. The PDF is written
// atomically and is never committed or uploaded by this command.
func Download(ctx context.Context, rawURL, outputPath, tokenPath string, client *http.Client) (DownloadResult, error) {
	return downloadWithRewrite(ctx, rawURL, outputPath, tokenPath, client, defaultPrivateURL)
}

type privateURLRewriter func(parsed *url.URL) error

func defaultPrivateURL(parsed *url.URL) error {
	if parsed == nil {
		return fmt.Errorf("无效的官方文件地址")
	}
	host := parsed.Hostname()
	if strings.Contains(host, "-private.") {
		return nil
	}
	const suffix = ".ykt.cbern.com.cn"
	if !strings.HasSuffix(host, suffix) || strings.HasSuffix(host, "-private"+suffix) {
		return fmt.Errorf("该地址不是可切换为私有访问的官方资源域名")
	}
	privateHost := strings.TrimSuffix(host, suffix) + "-private" + suffix
	if port := parsed.Port(); port != "" {
		privateHost += ":" + port
	}
	parsed.Host = privateHost
	return nil
}

// assetMirrorURLs returns equivalent official CDN URLs in the order they
// should be attempted: the official URL we received first, then the other
// numbered public nodes in official order (r1 → r2 → r3). This mirrors the
// official catalog's node list without pinning r2 or r3 as the primary host.
// Non-mirror hosts are returned unchanged.
func assetMirrorURLs(parsed *url.URL) []*url.URL {
	if parsed == nil {
		return nil
	}
	match := officialMirrorHostPattern.FindStringSubmatch(strings.ToLower(parsed.Hostname()))
	if len(match) != 2 {
		u := *parsed
		return []*url.URL{&u}
	}
	// Keep the supplied node first, then fall back through the remaining
	// official numbering order. Never pin the primary download to r2/r3.
	primary := match[1]
	order := []string{primary}
	for _, number := range []string{"1", "2", "3"} {
		if number != primary {
			order = append(order, number)
		}
	}
	privacy := ""
	if strings.Contains(strings.ToLower(parsed.Hostname()), "-private.") {
		privacy = "-private"
	}
	port := parsed.Port()
	out := make([]*url.URL, 0, len(order))
	for _, number := range order {
		u := *parsed
		host := "r" + number + "-ndr" + privacy + ".ykt.cbern.com.cn"
		if port != "" {
			host = net.JoinHostPort(host, port)
		}
		u.Host = host
		out = append(out, &u)
	}
	return out
}

func downloadWithRewrite(ctx context.Context, rawURL, outputPath, tokenPath string, client *http.Client, toPrivate privateURLRewriter) (DownloadResult, error) {
	rawURL = strings.TrimSpace(rawURL)
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return DownloadResult{}, fmt.Errorf("无效的官方文件地址")
	}
	if strings.TrimSpace(outputPath) == "" {
		return DownloadResult{}, fmt.Errorf("输出文件路径为空")
	}
	if client == nil {
		client = defaultDownloadHTTPClient()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	baseURLs := assetMirrorURLs(parsed)
	if !strings.Contains(parsed.Hostname(), "-private.") {
		var firstErr error
		authRejected := false
		for _, candidate := range baseURLs {
			tmp, result, status, fetchErr := fetchAttempt(ctx, client, candidate.String(), outputPath, nil)
			if fetchErr == nil {
				if renameErr := publishDownload(tmp, outputPath); renameErr != nil {
					return DownloadResult{}, renameErr
				}
				result.Path = outputPath
				return result, nil
			}
			if firstErr == nil {
				firstErr = fetchErr
			}
			if isAuthStatus(status) {
				authRejected = true
			}
			if ctx.Err() != nil {
				return DownloadResult{}, fetchErr
			}
		}
		if !authRejected {
			return DownloadResult{}, firstErr
		}
	}

	privateURLs := make([]*url.URL, 0, len(baseURLs))
	var rewriteErr error
	for _, candidate := range baseURLs {
		privateURL := *candidate
		if err := toPrivate(&privateURL); err != nil {
			rewriteErr = err
			continue
		}
		privateURLs = append(privateURLs, &privateURL)
	}
	if len(privateURLs) == 0 {
		if rewriteErr == nil {
			rewriteErr = fmt.Errorf("该地址不是可切换为私有访问的官方资源域名")
		}
		return DownloadResult{}, rewriteErr
	}
	if tokenPath == "" {
		tokenPath, err = DefaultTokenPath()
		if err != nil {
			return DownloadResult{}, err
		}
	}
	creds, err := LoadCredentials(tokenPath)
	if err != nil {
		return DownloadResult{}, fmt.Errorf("该官方文件需要登录态，但读取登录凭据失败: %w；请先在课藏中扫码登录官方账号", err)
	}

	// Private CDN: first use the official MAC header with an open-ended Range.
	// Some legacy PDFs reject the MAC form but accept the official browser's
	// accessToken query parameter, so that is a safe fallback.
	var lastErr error
	var lastSafeURL string
	for _, privateURL := range privateURLs {
		signedURL := privateURL.String()
		modify := func(req *http.Request) error {
			req.Header.Set("Range", "bytes=0-")
			return creds.SignRequest(req, time.Now())
		}
		tmp, result, _, signedErr := fetchAttempt(ctx, client, signedURL, outputPath, modify)
		if signedErr == nil {
			if renameErr := publishDownload(tmp, outputPath); renameErr != nil {
				return DownloadResult{}, renameErr
			}
			result.Path = outputPath
			result.Authenticated = true
			return result, nil
		}
		lastErr = signedErr
		lastSafeURL = signedURL

		queryURL := *privateURL
		query := queryURL.Query()
		query.Set("accessToken", creds.AccessToken())
		queryURL.RawQuery = query.Encode()
		tmp, result, _, queryErr := fetchAttempt(ctx, client, queryURL.String(), outputPath, nil)
		if queryErr == nil {
			if renameErr := publishDownload(tmp, outputPath); renameErr != nil {
				return DownloadResult{}, renameErr
			}
			result.Path = outputPath
			result.Authenticated = true
			return result, nil
		}
		lastErr = queryErr
		if ctx.Err() != nil {
			break
		}
	}
	// Never include queryURL in the returned error: it contains the token.
	return DownloadResult{}, sanitizeDownloadError(lastErr, lastSafeURL, creds.AccessToken())
}

func sanitizeDownloadError(err error, safeURL, accessToken string) error {
	if err == nil {
		return nil
	}
	var statusErr *downloadStatusError
	if errors.As(err, &statusErr) && statusErr != nil {
		statusErr.URL = redactURL(safeURL)
		return err
	}
	if accessToken != "" && strings.Contains(err.Error(), accessToken) {
		sanitized := strings.ReplaceAll(err.Error(), accessToken, "[REDACTED]")
		sanitized = strings.ReplaceAll(sanitized, url.QueryEscape(accessToken), "[REDACTED]")
		return fmt.Errorf("%s", sanitized)
	}
	return err
}

func isAuthStatus(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusBadRequest || status == http.StatusNotFound
}

// fetchAttempt streams one successful HTTP response to a temporary file next
// to outputPath. It returns an HTTP status even on failure so callers can
// decide whether an authenticated fallback makes sense.
func fetchAttempt(ctx context.Context, client *http.Client, rawURL, outputPath string, modify func(*http.Request) error) (string, DownloadResult, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", DownloadResult{}, 0, fmt.Errorf("创建下载请求失败")
	}
	req.Header.Set("User-Agent", downloadUserAgent)
	req.Header.Set("Accept", "application/pdf,*/*")
	if modify != nil {
		if err := modify(req); err != nil {
			return "", DownloadResult{}, 0, err
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", DownloadResult{}, 0, fmt.Errorf("下载官方文件失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", DownloadResult{}, resp.StatusCode, &downloadStatusError{Status: resp.StatusCode, URL: redactURL(rawURL), Body: string(body)}
	}
	if resp.StatusCode == http.StatusPartialContent {
		// A signed GET may validly return a complete 206. Reject partial
		// range responses instead of silently saving a truncated PDF.
		match := contentRangePattern.FindStringSubmatch(strings.TrimSpace(resp.Header.Get("Content-Range")))
		if len(match) != 4 {
			return "", DownloadResult{}, resp.StatusCode, fmt.Errorf("官方文件返回了不完整的范围响应")
		}
		var start, end, total int64
		_, _ = fmt.Sscan(match[1], &start)
		_, _ = fmt.Sscan(match[2], &end)
		_, _ = fmt.Sscan(match[3], &total)
		if start != 0 || end+1 != total || total <= 0 {
			return "", DownloadResult{}, resp.StatusCode, fmt.Errorf("官方文件返回了不完整的范围响应")
		}
	}
	if err := os.MkdirAll(filepath.Dir(outputPath), 0o755); err != nil {
		return "", DownloadResult{}, 0, fmt.Errorf("创建下载目录失败: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(outputPath), ".textbook-download-*.part")
	if err != nil {
		return "", DownloadResult{}, 0, fmt.Errorf("创建下载临时文件失败: %w", err)
	}
	tmpPath := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmpPath)
		}
	}()
	reader := bufio.NewReaderSize(resp.Body, 64*1024)
	header, err := reader.Peek(5)
	if err != nil || string(header) != "%PDF-" {
		_ = tmp.Close()
		return "", DownloadResult{}, 0, fmt.Errorf("官方地址返回的内容不是 PDF")
	}
	hash := sha256.New()
	written, err := io.Copy(io.MultiWriter(tmp, hash), reader)
	if err != nil {
		_ = tmp.Close()
		return "", DownloadResult{}, 0, fmt.Errorf("读取官方 PDF 失败: %w", err)
	}
	if resp.ContentLength >= 0 && written != resp.ContentLength {
		_ = tmp.Close()
		return "", DownloadResult{}, 0, fmt.Errorf("官方 PDF 下载不完整")
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return "", DownloadResult{}, 0, fmt.Errorf("设置 PDF 权限失败: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", DownloadResult{}, 0, fmt.Errorf("同步 PDF 文件失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", DownloadResult{}, 0, fmt.Errorf("关闭 PDF 文件失败: %w", err)
	}
	keep = true
	return tmpPath, DownloadResult{Bytes: written, SHA256: hex.EncodeToString(hash.Sum(nil))}, resp.StatusCode, nil
}

func publishDownload(tmpPath, outputPath string) error {
	if err := os.Rename(tmpPath, outputPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("保存 PDF 失败: %w", err)
	}
	return nil
}
