package localapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	officialUpdateRepository = "mcAmiya/kecang-textbook-vault"
	officialUpdateURL        = "https://api.github.com/repos/" + officialUpdateRepository + "/releases/latest"
	updateSuccessTTL         = 6 * time.Hour
	updateFailureTTL         = 10 * time.Minute
	defaultUpdateTimeout     = 8 * time.Second
	maxReleaseBytes          = 1 << 20
	maxReleaseNotesRunes     = 5000
	checksumAssetName        = "SHA256SUMS.txt"
)

var (
	updateRepositoryPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	updateVersionPattern    = regexp.MustCompile(`^[vV]?([0-9]+)\.([0-9]+)\.([0-9]+)$`)
	sha256DigestPattern     = regexp.MustCompile(`^[a-fA-F0-9]{64}$`)
)

// UpdateStatus is the only update information exposed to the browser. Release
// notes are plain text and links are built or validated by the backend; the
// web page never renders GitHub's response as HTML.
type UpdateStatus struct {
	CurrentVersion  string `json:"current_version"`
	LatestVersion   string `json:"latest_version,omitempty"`
	Available       bool   `json:"available"`
	Status          string `json:"status"`
	ReleaseURL      string `json:"release_url,omitempty"`
	DownloadURL     string `json:"download_url,omitempty"`
	DownloadName    string `json:"download_name,omitempty"`
	AssetSHA256     string `json:"asset_sha256,omitempty"`
	ChecksumURL     string `json:"checksum_url,omitempty"`
	CanInstall      bool   `json:"can_install,omitempty"`
	InstallState    string `json:"install_state,omitempty"`
	InstallMessage  string `json:"install_message,omitempty"`
	InstallProgress int    `json:"install_progress,omitempty"`
	ReleaseNotes    string `json:"release_notes,omitempty"`
	PublishedAt     string `json:"published_at,omitempty"`
	CheckedAt       string `json:"checked_at,omitempty"`
	Stale           bool   `json:"stale,omitempty"`
	Message         string `json:"message,omitempty"`
}

type githubRelease struct {
	TagName     string `json:"tag_name"`
	Name        string `json:"name"`
	Body        string `json:"body"`
	PublishedAt string `json:"published_at"`
	Draft       bool   `json:"draft"`
	Prerelease  bool   `json:"prerelease"`
	Assets      []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
		Digest             string `json:"digest"`
	} `json:"assets"`
}

type updateSemver struct {
	major int
	minor int
	patch int
}

func parseUpdateVersion(value string) (updateSemver, bool) {
	match := updateVersionPattern.FindStringSubmatch(strings.TrimSpace(value))
	if match == nil {
		return updateSemver{}, false
	}
	parts := make([]int, 3)
	for i := 0; i < 3; i++ {
		number, err := strconv.Atoi(match[i+1])
		if err != nil {
			return updateSemver{}, false
		}
		parts[i] = number
	}
	return updateSemver{major: parts[0], minor: parts[1], patch: parts[2]}, true
}

func compareUpdateVersions(left, right updateSemver) int {
	for _, pair := range [][2]int{{left.major, right.major}, {left.minor, right.minor}, {left.patch, right.patch}} {
		if pair[0] < pair[1] {
			return -1
		}
		if pair[0] > pair[1] {
			return 1
		}
	}
	return 0
}

func validateUpdateEndpoint(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" || parsed.User != nil {
		return errors.New("地址无效")
	}
	if parsed.Scheme == "https" {
		return nil
	}
	if parsed.Scheme == "http" && loopbackHost(parsed.Host) {
		return nil
	}
	return errors.New("必须使用 HTTPS（仅本机回环地址可用于测试 http）")
}

func updateAssetName(goos, goarch string) string {
	extension := "tar.gz"
	if goos == "windows" {
		extension = "zip"
	}
	return "kecang-" + goos + "-" + goarch + "." + extension
}

func validReleaseAssetURL(raw, repository, assetName string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme != "https" || !strings.EqualFold(parsed.Hostname(), "github.com") || parsed.Port() != "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return ""
	}
	prefix := "/" + repository + "/releases/download/"
	if !strings.HasPrefix(parsed.Path, prefix) || path.Base(parsed.Path) != assetName {
		return ""
	}
	return parsed.String()
}

func releasePageURL(repository, tag string) string {
	return "https://github.com/" + repository + "/releases/tag/" + url.PathEscape(tag)
}

func cleanReleaseNotes(value string) string {
	value = strings.ReplaceAll(value, "\r\n", "\n")
	value = strings.ReplaceAll(value, "\r", "\n")
	var cleaned strings.Builder
	cleaned.Grow(len(value))
	count := 0
	truncated := false
	for _, char := range value {
		if char == 0 || (unicode.IsControl(char) && char != '\n' && char != '\t') {
			continue
		}
		if count >= maxReleaseNotesRunes {
			truncated = true
			break
		}
		cleaned.WriteRune(char)
		count++
	}
	result := strings.TrimSpace(cleaned.String())
	if truncated {
		result += "\n…"
	}
	return result
}

func normalizeAssetDigest(value string) string {
	value = strings.TrimSpace(value)
	if len(value) != len("sha256:")+64 || !strings.EqualFold(value[:len("sha256:")], "sha256:") {
		return ""
	}
	digest := value[len("sha256:"):]
	if !sha256DigestPattern.MatchString(digest) {
		return ""
	}
	return strings.ToLower(digest)
}

// CheckUpdate returns a cached result for automatic checks. force bypasses the
// TTL for an explicit user check. Network work is serialized and bounded; a
// failure never changes catalogue, login or download state. If an earlier
// successful result exists, it is kept and marked stale.
func (a *App) CheckUpdate(ctx context.Context, force bool) UpdateStatus {
	a.updateMu.Lock()
	defer a.updateMu.Unlock()

	now := a.nowFn()
	if !force && !a.updateNextCheck.IsZero() && now.Before(a.updateNextCheck) {
		return a.updateState
	}
	requestCtx, cancel := context.WithTimeout(ctx, a.updateTimeout)
	defer cancel()
	fresh := a.fetchUpdateStatus(requestCtx)
	checkedAt := now.UTC().Format(time.RFC3339)

	if fresh.Status == "error" {
		a.updateNextCheck = now.Add(updateFailureTTL)
		if a.updateHasSuccess {
			stale := a.updateState
			stale.Stale = true
			stale.Message = fresh.Message
			a.updateState = stale
		} else {
			fresh.CurrentVersion = a.version
			fresh.CheckedAt = checkedAt
			a.updateState = fresh
		}
		return a.updateState
	}

	fresh.CurrentVersion = a.version
	fresh.CheckedAt = checkedAt
	a.updateState = fresh
	if fresh.Status != "disabled" && fresh.Status != "unchecked" {
		a.updateHasSuccess = true
		a.updateNextCheck = now.Add(updateSuccessTTL)
	} else if fresh.Status == "disabled" {
		a.updateHasSuccess = false
		a.updateNextCheck = now.Add(updateSuccessTTL)
	} else {
		a.updateNextCheck = now.Add(updateFailureTTL)
	}
	return a.updateState
}

func (a *App) fetchUpdateStatus(ctx context.Context) UpdateStatus {
	status := UpdateStatus{CurrentVersion: a.version}
	if a.updateDisabled {
		status.Status = "disabled"
		status.Message = "此构建未启用更新检查。"
		return status
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, a.updateURL, nil)
	if err != nil {
		status.Status = "error"
		status.Message = "更新检查地址配置无效；不影响教材获取。"
		return status
	}
	userAgentVersion := a.version
	if !updateVersionPattern.MatchString(userAgentVersion) {
		userAgentVersion = "dev"
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	request.Header.Set("User-Agent", "kecang/"+userAgentVersion)

	response, err := a.updateClient.Do(request)
	if err != nil {
		status.Status = "error"
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			status.Message = "连接 GitHub 超时，请稍后重试；不影响教材获取。"
		} else {
			status.Message = "暂时无法连接 GitHub 检查更新；不影响教材获取。"
		}
		return status
	}
	defer response.Body.Close()

	switch response.StatusCode {
	case http.StatusOK:
	case http.StatusForbidden, http.StatusTooManyRequests:
		status.Status = "error"
		status.Message = "GitHub 暂时限制了更新检查频率，请稍后再试；不影响教材获取。"
		return status
	case http.StatusNotFound:
		status.Status = "error"
		status.Message = "更新服务暂时没有可用的正式版本信息，请稍后重试。"
		return status
	default:
		status.Status = "error"
		status.Message = fmt.Sprintf("更新服务暂时不可用（HTTP %d），请稍后重试。", response.StatusCode)
		return status
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, maxReleaseBytes+1))
	if err != nil {
		status.Status = "error"
		status.Message = "读取更新信息失败，请稍后重试；不影响教材获取。"
		return status
	}
	if len(body) > maxReleaseBytes {
		status.Status = "error"
		status.Message = "更新信息异常地大，已忽略；请打开 GitHub 发布页查看。"
		return status
	}
	var release githubRelease
	if err := json.Unmarshal(body, &release); err != nil {
		status.Status = "error"
		status.Message = "更新服务返回了无法识别的信息，请稍后重试。"
		return status
	}
	latestTag := strings.TrimSpace(release.TagName)
	latest, ok := parseUpdateVersion(latestTag)
	if !ok || release.Draft || release.Prerelease || !utf8.ValidString(latestTag) {
		status.Status = "error"
		status.Message = "更新服务返回的版本标签无法识别，请打开 GitHub 发布页查看。"
		return status
	}
	status.LatestVersion = latestTag
	status.ReleaseURL = releasePageURL(a.updateRepository, latestTag)
	if published, err := time.Parse(time.RFC3339, release.PublishedAt); err == nil {
		status.PublishedAt = published.UTC().Format(time.RFC3339)
	}

	current, ok := parseUpdateVersion(a.version)
	if !ok {
		status.Status = "development"
		status.Message = "当前是开发版或版本号无法识别，无法自动判断更新；可查看最新正式版。"
		return status
	}
	if compareUpdateVersions(latest, current) <= 0 {
		status.Status = "current"
		status.Message = "已是最新版本。"
		return status
	}

	status.Status = "available"
	status.Available = true
	status.Message = "发现新版本 " + latestTag + "。"
	status.ReleaseNotes = cleanReleaseNotes(release.Body)
	wantedAsset := updateAssetName(runtime.GOOS, runtime.GOARCH)
	for _, asset := range release.Assets {
		switch asset.Name {
		case wantedAsset:
			if downloadURL := validReleaseAssetURL(asset.BrowserDownloadURL, a.updateRepository, wantedAsset); downloadURL != "" {
				status.DownloadURL = downloadURL
				status.DownloadName = wantedAsset
				status.AssetSHA256 = normalizeAssetDigest(asset.Digest)
			}
		case checksumAssetName:
			if checksumURL := validReleaseAssetURL(asset.BrowserDownloadURL, a.updateRepository, checksumAssetName); checksumURL != "" {
				status.ChecksumURL = checksumURL
			}
		}
	}
	status.CanInstall = status.DownloadURL != "" && status.AssetSHA256 != ""
	return status
}

func (a *App) handleUpdateStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	writeJSON(w, http.StatusOK, a.withUpdateInstallProgress(a.CheckUpdate(r.Context(), false)))
}

func (a *App) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	writeJSON(w, http.StatusOK, a.withUpdateInstallProgress(a.CheckUpdate(r.Context(), true)))
}
