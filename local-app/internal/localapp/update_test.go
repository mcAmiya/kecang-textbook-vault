package localapp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newUpdateTestApp(t *testing.T, endpoint, version string) *App {
	t.Helper()
	dir := t.TempDir()
	app, err := New(Options{
		Catalog: testState(), TokenPath: filepath.Join(dir, "token.json"), OutDir: filepath.Join(dir, "downloads"),
		Version: version, UpdateURL: endpoint, UpdateRepository: officialUpdateRepository,
	})
	if err != nil {
		t.Fatal(err)
	}
	return app
}

func TestUpdateVersionParsingAndOrdering(t *testing.T) {
	for raw, want := range map[string]updateSemver{
		"v0.1.2":  {0, 1, 2},
		"V1.20.3": {1, 20, 3},
		"2.0.0":   {2, 0, 0},
	} {
		got, ok := parseUpdateVersion(raw)
		if !ok || got != want {
			t.Fatalf("parseUpdateVersion(%q) = %+v, %v; want %+v", raw, got, ok, want)
		}
	}
	for _, raw := range []string{"", "dev", "v0.1", "v0.1.2-beta", "v0.1.2.3", "v-1.0.0"} {
		if _, ok := parseUpdateVersion(raw); ok {
			t.Fatalf("parseUpdateVersion(%q) unexpectedly accepted", raw)
		}
	}
	if compareUpdateVersions(updateSemver{0, 1, 2}, updateSemver{0, 1, 10}) >= 0 {
		t.Fatal("numeric patch components must be compared numerically")
	}
	if compareUpdateVersions(updateSemver{1, 0, 0}, updateSemver{0, 99, 99}) <= 0 {
		t.Fatal("major version must take precedence")
	}
	if compareUpdateVersions(updateSemver{0, 1, 2}, updateSemver{0, 1, 2}) != 0 {
		t.Fatal("identical versions must compare equal")
	}
}

func TestUpdateFetchAvailableAndOfficialLinks(t *testing.T) {
	var requests atomic.Int32
	digest := strings.Repeat("ab", 32)
	asset := updateAssetName(runtime.GOOS, runtime.GOARCH)
	archiveURL := "https://github.com/" + officialUpdateRepository + "/releases/download/v0.2.0/" + asset
	checksumURL := "https://github.com/" + officialUpdateRepository + "/releases/download/v0.2.0/" + checksumAssetName
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet {
			t.Errorf("method = %s", r.Method)
		}
		if r.Header.Get("Accept") != "application/vnd.github+json" || r.Header.Get("X-GitHub-Api-Version") != "2022-11-28" {
			t.Errorf("missing GitHub API headers: %v", r.Header)
		}
		if r.Header.Get("User-Agent") != "kecang/v0.1.1" {
			t.Errorf("user-agent = %q", r.Header.Get("User-Agent"))
		}
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("update check must not carry account credentials")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": "v0.2.0", "name": "课藏 v0.2.0", "body": "### 更新\r\n- 修复\x00问题\n- 更省内存",
			"published_at": "2026-12-31T01:00:00Z", "draft": false, "prerelease": false,
			"assets": []map[string]string{
				{"name": asset, "browser_download_url": archiveURL, "digest": "sha256:" + strings.ToUpper(digest)},
				{"name": checksumAssetName, "browser_download_url": checksumURL},
			},
		})
	}))
	defer server.Close()
	app := newUpdateTestApp(t, server.URL, "v0.1.1")
	status := app.CheckUpdate(context.Background(), false)
	if status.Status != "available" || !status.Available || status.CurrentVersion != "v0.1.1" || status.LatestVersion != "v0.2.0" {
		t.Fatalf("unexpected status: %+v", status)
	}
	if status.DownloadURL != archiveURL || status.DownloadName != asset || status.AssetSHA256 != digest || status.ChecksumURL != checksumURL || !status.CanInstall {
		t.Fatalf("unexpected verified release assets: %+v", status)
	}
	if status.ReleaseURL != "https://github.com/"+officialUpdateRepository+"/releases/tag/v0.2.0" || status.PublishedAt != "2026-12-31T01:00:00Z" {
		t.Fatalf("unexpected release metadata: %+v", status)
	}
	if status.ReleaseNotes != "### 更新\n- 修复问题\n- 更省内存" {
		t.Fatalf("release notes were not sanitized as plain text: %q", status.ReleaseNotes)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d, want 1", requests.Load())
	}
	// An automatic check within the success TTL must return the cached result.
	if cached := app.CheckUpdate(context.Background(), false); cached.Status != "available" || requests.Load() != 1 {
		t.Fatalf("automatic cache miss: status=%+v requests=%d", cached, requests.Load())
	}
}

func TestUpdateFetchCurrentDevelopmentAndInvalidPlatformAsset(t *testing.T) {
	release := map[string]any{
		"tag_name": "v0.2.0", "body": "notes", "published_at": "2026-12-31T01:00:00Z",
		"assets": []map[string]string{
			{"name": updateAssetName(runtime.GOOS, runtime.GOARCH), "browser_download_url": "https://evil.example/releases/download/v0.2.0/" + updateAssetName(runtime.GOOS, runtime.GOARCH), "digest": "sha256:" + strings.Repeat("c", 64)},
		},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _ = json.NewEncoder(w).Encode(release) }))
	defer server.Close()

	current := newUpdateTestApp(t, server.URL, "v0.2.0")
	if status := current.CheckUpdate(context.Background(), true); status.Status != "current" || status.Available || status.LatestVersion != "v0.2.0" {
		t.Fatalf("same version should be current: %+v", status)
	}
	current = newUpdateTestApp(t, server.URL, "v0.3.0")
	if status := current.CheckUpdate(context.Background(), true); status.Status != "current" || status.Available {
		t.Fatalf("newer local version must not be offered a downgrade: %+v", status)
	}

	dev := newUpdateTestApp(t, server.URL, "dev")
	if status := dev.CheckUpdate(context.Background(), true); status.Status != "development" || status.Available || status.ReleaseURL == "" {
		t.Fatalf("development build should only expose release information: %+v", status)
	}

	unsafe := newUpdateTestApp(t, server.URL, "v0.1.1")
	if status := unsafe.CheckUpdate(context.Background(), true); status.Status != "available" || !status.Available || status.DownloadURL != "" || status.ChecksumURL != "" || status.AssetSHA256 != "" || status.CanInstall {
		t.Fatalf("untrusted asset URL leaked into download fields: %+v", status)
	}
}

func TestUpdateFetchIgnoresDraftPrereleaseAndUnreleased(t *testing.T) {
	statusCode := http.StatusOK
	payload := `{"tag_name":"v0.2.0","draft":false,"prerelease":false,"assets":[]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(statusCode)
		_, _ = w.Write([]byte(payload))
	}))
	defer server.Close()
	app := newUpdateTestApp(t, server.URL, "v0.1.1")
	cases := []struct {
		name string
		code int
		body string
		want string
	}{
		{"draft", 200, `{"tag_name":"v0.2.0","draft":true,"assets":[]}`, ""},
		{"prerelease", 200, `{"tag_name":"v0.2.0","prerelease":true,"assets":[]}`, ""},
		{"non-semver tag", 200, `{"tag_name":"nightly-abc","assets":[]}`, ""},
		{"invalid JSON", 200, `{broken`, ""},
		{"missing release", 404, `{}`, "没有可用"},
		{"rate limited", 403, `{}`, "限制了更新检查频率"},
		{"too many requests", 429, `{}`, "限制了更新检查频率"},
		{"server error", 503, `{}`, "HTTP 503"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			statusCode, payload = tc.code, tc.body
			status := app.CheckUpdate(context.Background(), true)
			if status.Status != "error" || status.Available || status.DownloadURL != "" {
				t.Fatalf("unexpected status: %+v", status)
			}
			if tc.want != "" && !strings.Contains(status.Message, tc.want) {
				t.Fatalf("message = %q, want substring %q", status.Message, tc.want)
			}
			if tc.want == "" && status.Message == "" {
				t.Fatal("error status should explain the failure")
			}
		})
	}
}

func TestUpdateTimeoutAndOversizedBodyAreFailures(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		_, _ = w.Write([]byte(`{"tag_name":"v0.2.0","assets":[]}`))
	}))
	defer slow.Close()
	app := newUpdateTestApp(t, slow.URL, "v0.1.1")
	app.updateTimeout = 20 * time.Millisecond
	app.updateClient.Timeout = 20 * time.Millisecond
	if status := app.CheckUpdate(context.Background(), true); status.Status != "error" || !strings.Contains(status.Message, "超时") {
		t.Fatalf("timeout status: %+v", status)
	}

	large := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"tag_name":"v0.2.0","body":"` + strings.Repeat("x", maxReleaseBytes) + `"}`))
	}))
	defer large.Close()
	app = newUpdateTestApp(t, large.URL, "v0.1.1")
	if status := app.CheckUpdate(context.Background(), true); status.Status != "error" || !strings.Contains(status.Message, "异常地大") {
		t.Fatalf("oversized response status: %+v", status)
	}
}

func TestUpdateCheckCachesAndKeepsLastSuccessfulResultWhenStale(t *testing.T) {
	var requests atomic.Int32
	var fail atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if fail.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": "v0.2.0", "body": "release", "assets": []map[string]string{}})
	}))
	defer server.Close()
	now := time.Date(2026, 12, 31, 1, 0, 0, 0, time.UTC)
	app := newUpdateTestApp(t, server.URL, "v0.1.1")
	app.nowFn = func() time.Time { return now }
	first := app.CheckUpdate(context.Background(), false)
	if first.Status != "available" || first.CheckedAt != "2026-12-31T01:00:00Z" {
		t.Fatalf("first check = %+v", first)
	}
	now = now.Add(updateSuccessTTL - time.Second)
	if second := app.CheckUpdate(context.Background(), false); second.Status != "available" || requests.Load() != 1 {
		t.Fatalf("cached check = %+v, requests=%d", second, requests.Load())
	}

	// A forced failure must not erase the last known good answer or suggest
	// upgrading to an invalid version.
	fail.Store(true)
	stale := app.CheckUpdate(context.Background(), true)
	if stale.Status != "available" || !stale.Available || !stale.Stale || stale.LatestVersion != "v0.2.0" || !strings.Contains(stale.Message, "HTTP 503") {
		t.Fatalf("stale result = %+v", stale)
	}
	if requests.Load() != 2 {
		t.Fatalf("forced check requests = %d, want 2", requests.Load())
	}

	// A recovered check replaces the stale result.
	fail.Store(false)
	now = now.Add(updateFailureTTL + time.Second)
	recovered := app.CheckUpdate(context.Background(), false)
	if recovered.Status != "available" || recovered.Stale || requests.Load() != 3 {
		t.Fatalf("recovered result = %+v, requests=%d", recovered, requests.Load())
	}
}

func TestUpdateDisabledAndConfigurationValidation(t *testing.T) {
	dir := t.TempDir()
	app, err := New(Options{Catalog: testState(), TokenPath: filepath.Join(dir, "token.json"), OutDir: filepath.Join(dir, "downloads"), Version: "v0.1.1", DisableUpdateCheck: true, UpdateURL: ""})
	if err != nil {
		t.Fatal(err)
	}
	status := app.CheckUpdate(context.Background(), true)
	if status.Status != "disabled" || status.Available || status.DownloadURL != "" {
		t.Fatalf("disabled check = %+v", status)
	}
	for _, raw := range []string{"http://github.com/example/releases/latest", "https://user:pass@api.github.com/x", "file:///tmp/release.json", "not a url"} {
		if err := validateUpdateEndpoint(raw); err == nil {
			t.Fatalf("endpoint %q should be rejected", raw)
		}
	}
	for _, raw := range []string{"https://api.github.com/repos/mcAmiya/kecang-textbook-vault/releases/latest", "http://127.0.0.1:1234/releases/latest"} {
		if err := validateUpdateEndpoint(raw); err != nil {
			t.Fatalf("endpoint %q rejected: %v", raw, err)
		}
	}
	if _, err := New(Options{Catalog: testState(), TokenPath: filepath.Join(dir, "token.json"), OutDir: filepath.Join(dir, "downloads"), UpdateRepository: "not-a-repo"}); err == nil {
		t.Fatal("invalid update repository accepted")
	}
}

func TestUpdateNotesAreBoundedPlainText(t *testing.T) {
	notes := cleanReleaseNotes(strings.Repeat("界", maxReleaseNotesRunes+50))
	if !strings.HasSuffix(notes, "…") || len([]rune(notes)) > maxReleaseNotesRunes+2 {
		t.Fatalf("notes length = %d runes, suffix=%q", len([]rune(notes)), notes[len(notes)-3:])
	}
	if got := cleanReleaseNotes("a\r\nb\rc\x00d\x07e\t"); got != "a\nb\ncde" {
		t.Fatalf("cleanReleaseNotes = %q", got)
	}
	if got := normalizeAssetDigest("sha256:" + strings.Repeat("AB", 32)); got != strings.Repeat("ab", 32) {
		t.Fatalf("normalizeAssetDigest = %q", got)
	}
	if got := normalizeAssetDigest("md5:abc"); got != "" {
		t.Fatalf("non-SHA-256 digest accepted: %q", got)
	}
}

func TestUpdateHTTPRoutesAndPOSTGuard(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": "v0.2.0", "assets": []map[string]string{}})
	}))
	defer server.Close()
	app := newUpdateTestApp(t, server.URL, "v0.1.1")
	now := time.Date(2026, 12, 31, 1, 0, 0, 0, time.UTC)
	app.nowFn = func() time.Time { return now }

	get := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:3210"+path, nil)
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, req)
		return rec
	}
	rec := get(http.MethodGet, "/api/update/status")
	if rec.Code != http.StatusOK {
		t.Fatalf("status route = %d, body=%s", rec.Code, rec.Body)
	}
	var status UpdateStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil || status.Status != "available" || status.CurrentVersion != "v0.1.1" {
		t.Fatalf("status response = %+v, err=%v", status, err)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d, want 1", requests.Load())
	}

	// GET /api/update/check is not allowed, and an automatic refresh inside
	// its TTL is served from cache.
	if rec := get(http.MethodGet, "/api/update/check"); rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodPost {
		t.Fatalf("check guard = %d, allow=%q", rec.Code, rec.Header().Get("Allow"))
	}
	post := func(origin, contentType string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:3210/api/update/check", nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, req)
		return rec
	}
	if rec := post("https://evil.example", "application/json"); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin manual check = %d, want 403", rec.Code)
	}
	if rec := post("http://127.0.0.1:3210", "text/plain"); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("non-JSON manual check = %d, want 415", rec.Code)
	}
	if rec := post("http://127.0.0.1:3210", "application/json"); rec.Code != http.StatusOK || requests.Load() != 2 {
		t.Fatalf("manual check = %d, requests=%d, body=%s", rec.Code, requests.Load(), rec.Body)
	}
}
