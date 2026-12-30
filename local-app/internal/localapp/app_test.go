package localapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"textbook-sync/internal/smartedu"
	"textbook-sync/internal/textbook"
)

const (
	firstBookID  = "11111111-1111-1111-1111-111111111111"
	secondBookID = "22222222-2222-2222-2222-222222222222"
	currentURL   = "https://example.test/assets/first.pkg/current.pdf"
	historyURL   = "https://example.test/assets_document/first.pkg/pdf.pdf"
)

func testState() textbook.State {
	return textbook.State{
		SchemaVersion: 3,
		Catalog: textbook.CatalogState{
			UpdatedAt: "2026-12-30T12:00:00Z",
			Taxonomy: &textbook.Taxonomy{
				Stages:        []string{"小学", "高中"},
				StageSubjects: map[string][]string{"小学": {"数学"}, "高中": {"语文"}},
				StageEditions: map[string][]string{"高中": {"统编版"}},
			},
		},
		Books: []textbook.Book{
			{
				ID: firstBookID, Active: true, FirstSeenAt: "2026-01-01T00:00:00Z", LastChangedAt: "2026-08-18T04:25:30Z",
				Metadata: textbook.Metadata{
					Title: "普通高中教科书·语文必修 上册", Stage: "高中", Grade: "高中年级", Subject: "语文",
					Edition: "统编版", Volume: "必修 上册", Publisher: "人民教育出版社", ISBN: "9787107336676",
					CoverURL: "https://example.test/cover.jpg", OfficialPDFURL: currentURL,
					OriginalPDFName: "语文_当前.pdf", FileSize: 17675820, MD5: "f8e3ebf065311378561be9f6c552fd50-3", UpstreamUpdatedAt: "2026-08-18T12:25:30+08:00",
				},
				Versions: []textbook.Version{
					{SourceURL: historyURL, FileSize: 6402313, MD5: "dc1716471bbc8f2c930c84ea1ec9a4cf", UpstreamUpdatedAt: "2022-10-15T08:46:02Z", Origin: "backfill"},
					{SourceURL: currentURL, FileSize: 17675820, MD5: "f8e3ebf065311378561be9f6c552fd50-3"},
				},
			},
			{
				ID: secondBookID, Active: false, FirstSeenAt: "2025-01-01T00:00:00Z",
				Metadata: textbook.Metadata{Title: "已下架的示例教材", Stage: "小学", Subject: "数学", OfficialPDFURL: "https://example.test/assets/second.pkg/current.pdf", FileSize: 12345, MD5: "abc123"},
			},
		},
	}
}

func newTestApp(t *testing.T, state textbook.State) *App {
	t.Helper()
	dir := t.TempDir()
	app, err := New(Options{State: state, TokenPath: filepath.Join(dir, "token.json"), OutDir: filepath.Join(dir, "downloads")})
	if err != nil {
		t.Fatal(err)
	}
	return app
}

func fakeCredentials() *smartedu.Credentials {
	return &smartedu.Credentials{
		Token: map[string]any{"access_token": "secret-access-token", "mac_key": "secret-mac-key", "user_id": "user-123"},
	}
}

func allowAuthenticatedProfile(app *App) {
	app.loadFn = func(string) (*smartedu.Credentials, error) { return fakeCredentials(), nil }
	app.profileFn = func(context.Context, *smartedu.Credentials) (smartedu.Profile, error) {
		return smartedu.Profile{AvatarURL: "https://bdcs-file-1.ykt.cbern.com.cn/avatar.png"}, nil
	}
}

func TestCatalogOptionsAndPrivacy(t *testing.T) {
	app := newTestApp(t, testState())
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:3210/api/catalog", nil)
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("catalog status = %d, body=%s", rec.Code, rec.Body)
	}
	if rec.Header().Get("Content-Security-Policy") == "" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("missing security headers")
	}
	var payload catalogResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.GeneratedAt != "2026-12-30T12:00:00Z" || len(payload.Books) != 2 {
		t.Fatalf("unexpected catalogue: %+v", payload)
	}
	if payload.Taxonomy == nil || len(payload.Taxonomy.Stages) != 2 || len(payload.Taxonomy.StageSubjects["高中"]) != 1 {
		t.Fatalf("official taxonomy was not projected to the browser: %+v", payload.Taxonomy)
	}
	first := payload.Books[0]
	if len(first.Options) != 2 {
		t.Fatalf("first book options = %d, want current + one historical version: %+v", len(first.Options), first.Options)
	}
	current, history := first.Options[0], first.Options[1]
	if current.Key != "current" || current.Kind != "current" || !current.Public || current.Label != "当前版本" {
		t.Fatalf("bad current option: %+v", current)
	}
	if history.Key != "v:1" || history.Kind != "history" || history.Public || history.Origin != "backfill" || history.Label != "历史版本 1" {
		t.Fatalf("bad history option: %+v", history)
	}
	if history.FileName != "pdf.pdf" || history.Size != 6402313 {
		t.Fatalf("historical file identity was lost: %+v", history)
	}
	second := payload.Books[1]
	if len(second.Options) != 1 || second.Options[0].Public || second.Active {
		t.Fatalf("withdrawn book must not be advertised as public: %+v", second)
	}
	body := rec.Body.String()
	for _, secret := range []string{historyURL, currentURL, "secret-access-token", "secret-mac-key"} {
		if strings.Contains(body, secret) {
			t.Fatalf("catalogue leaked source URL or credential %q", secret)
		}
	}
}

func TestPostGuards(t *testing.T) {
	app := newTestApp(t, testState())
	cases := []struct {
		name        string
		origin      string
		contentType string
		body        string
		want        int
	}{
		{"cross origin", "https://evil.example", "application/json", `{}`, http.StatusForbidden},
		{"wrong scheme", "https://127.0.0.1:3210", "application/json", `{}`, http.StatusForbidden},
		{"different port", "http://127.0.0.1:9999", "application/json", `{}`, http.StatusForbidden},
		{"dns rebinding host", "http://evil.example", "application/json", `{}`, http.StatusForbidden},
		{"form content type", "http://127.0.0.1:3210", "application/x-www-form-urlencoded", `{}`, http.StatusUnsupportedMediaType},
		{"same origin invalid body reaches handler", "http://127.0.0.1:3210", "application/json; charset=utf-8", `{}`, http.StatusBadRequest},
		{"trailing json value", "http://127.0.0.1:3210", "application/json", `{} {}`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:3210/api/download", strings.NewReader(tc.body))
			req.Header.Set("Origin", tc.origin)
			req.Header.Set("Content-Type", tc.contentType)
			rec := httptest.NewRecorder()
			app.Handler().ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d, body=%s", rec.Code, tc.want, rec.Body)
			}
		})
	}
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:3210/api/login", nil)
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodPost {
		t.Fatalf("login method guard = %d, allow=%q", rec.Code, rec.Header().Get("Allow"))
	}
	// A rebinding origin would match its own Host; the Host must also be a
	// loopback name before the handler accepts that same-origin request.
	req = httptest.NewRequest(http.MethodGet, "http://evil.example/", nil)
	rec = httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("rebound host on GET status = %d, want 403", rec.Code)
	}
}

func TestDownloadResolvesVersionsAndNeverOverwrites(t *testing.T) {
	state := testState()
	// Keep a same-URL, same-MD5 duplicate in state: it is the current object,
	// not an extra historical option.
	state.Books[0].Versions = append(state.Books[0].Versions, state.Books[0].Versions[1])
	app := newTestApp(t, state)
	allowAuthenticatedProfile(app)
	book, currentSource, _ := app.resolve(downloadItem{BookID: firstBookID, Version: "current"})
	existing, err := app.freshOutputPath(book, currentSource)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(existing), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(existing, []byte("older local copy"), 0o644); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var calls []string
	app.downloadFn = func(ctx context.Context, rawURL, outputPath, tokenPath string, client *http.Client) (smartedu.DownloadResult, error) {
		mu.Lock()
		calls = append(calls, rawURL)
		mu.Unlock()
		body := []byte("official bytes: " + rawURL)
		if err := os.WriteFile(outputPath, body, 0o644); err != nil {
			return smartedu.DownloadResult{}, err
		}
		return smartedu.DownloadResult{Path: outputPath, Bytes: int64(len(body)), SHA256: "0123456789abcdef", Authenticated: !strings.Contains(rawURL, "/assets/")}, nil
	}
	ts := httptest.NewServer(app.Handler())
	defer ts.Close()
	request := `{"items":[{"book_id":"` + firstBookID + `","version":"current"},{"book_id":"` + firstBookID + `","version":"v:1"},{"book_id":"` + firstBookID + `","version":"v:99"},{"book_id":"` + secondBookID + `","version":"current"}]}`
	resp, err := http.Post(ts.URL+"/api/download", "application/json", strings.NewReader(request))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("download status=%d body=%s", resp.StatusCode, body)
	}
	var result struct {
		OutDir  string            `json:"out_dir"`
		Results []downloadOutcome `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	if result.OutDir != app.OutputDir() || len(result.Results) != 4 {
		t.Fatalf("unexpected result envelope: %+v", result)
	}
	if !result.Results[0].OK || !result.Results[1].OK || result.Results[2].OK || !result.Results[3].OK {
		t.Fatalf("unexpected item outcomes: %+v", result.Results)
	}
	if result.Results[0].Path == existing {
		t.Fatal("existing local file was overwritten")
	}
	if result.Results[0].Path == result.Results[1].Path || result.Results[1].Path == existing {
		t.Fatal("output paths must be distinct")
	}
	if !strings.HasSuffix(result.Results[1].Path, "_历史版本1.pdf") || !strings.HasSuffix(result.Results[0].Path, "_当前版本_2.pdf") {
		t.Fatalf("unexpected output names: %q, %q", result.Results[0].Path, result.Results[1].Path)
	}
	original, err := os.ReadFile(existing)
	if err != nil || string(original) != "older local copy" {
		t.Fatalf("pre-existing file changed: %q, %v", original, err)
	}
	if result.Results[0].Authenticated || !result.Results[1].Authenticated || result.Results[3].Authenticated {
		t.Fatal("authentication flags were not taken from the download results")
	}
	for i := range calls {
		if strings.Contains(calls[i], "token") {
			t.Fatalf("source URL unexpectedly contains a token: %q", calls[i])
		}
	}
	if len(calls) != 3 || calls[0] != currentURL || calls[2] != "https://example.test/assets/second.pkg/current.pdf" {
		t.Fatalf("wrong download URLs or count: %+v", calls)
	}
}

func TestDownloadFailureRemovesPartialFile(t *testing.T) {
	app := newTestApp(t, testState())
	allowAuthenticatedProfile(app)
	book, historySource, _ := app.resolve(downloadItem{BookID: firstBookID, Version: "v:1"})
	outPath, err := app.freshOutputPath(book, historySource)
	if err != nil {
		t.Fatal(err)
	}
	app.downloadFn = func(ctx context.Context, rawURL, outputPath, tokenPath string, client *http.Client) (smartedu.DownloadResult, error) {
		if err := os.WriteFile(outputPath, []byte("partial"), 0o644); err != nil {
			return smartedu.DownloadResult{}, err
		}
		return smartedu.DownloadResult{}, errors.New("官方返回 HTTP 403")
	}
	body := `{"items":[{"book_id":"` + firstBookID + `","version":"v:1"}]}`
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:3210/api/download", strings.NewReader(body))
	req.Header.Set("Origin", "http://127.0.0.1:3210")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body)
	}
	var result struct {
		Results []downloadOutcome `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Results) != 1 || result.Results[0].OK || !strings.Contains(result.Results[0].Error, "403") {
		t.Fatalf("unexpected failure result: %+v", result.Results)
	}
	if _, err := os.Stat(outPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial file was left behind: %v", err)
	}
}

func pollAuth(t *testing.T, baseURL string, accept func(authStatus) bool) authStatus {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var last authStatus
	for time.Now().Before(deadline) {
		resp, err := http.Get(baseURL + "/api/auth/status")
		if err == nil {
			var current authStatus
			if err := json.NewDecoder(resp.Body).Decode(&current); err != nil {
				resp.Body.Close()
				t.Fatal(err)
			}
			resp.Body.Close()
			last = current
			if accept(last) {
				return last
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("auth status did not reach expected state; last=%+v", last)
	return last
}

func TestQRLoginPollsUntilSuccessWithoutLeakingSecrets(t *testing.T) {
	app := newTestApp(t, testState())
	app.loadFn = func(path string) (*smartedu.Credentials, error) {
		if _, err := os.Stat(path); err != nil {
			return nil, err
		}
		return fakeCredentials(), nil
	}
	var savedPath string
	app.saveFn = func(path string, creds *smartedu.Credentials) error {
		if creds.AccessToken() != "secret-access-token" {
			return errors.New("unexpected credentials")
		}
		savedPath = path
		return os.WriteFile(path, []byte(`{"fake":"credential"}`), 0o600)
	}
	var allowFinish = make(chan struct{})
	var finishOnce sync.Once
	finish := func() { finishOnce.Do(func() { close(allowFinish) }) }
	t.Cleanup(finish)
	var renderErr error
	var rendered atomic.Value
	app.loginFn = func(ctx context.Context, opts smartedu.LoginOptions) (*smartedu.Credentials, error) {
		if opts.RenderQR == nil {
			renderErr = errors.New("RenderQR is nil")
			return nil, renderErr
		}
		rawTicket := "https://example.test/official/login?ticket=secret-ticket-value"
		if err := opts.RenderQR(rawTicket); err != nil {
			renderErr = err
			return nil, err
		}
		rendered.Store(rawTicket)
		if _, err := io.WriteString(opts.StatusWriter, "请使用 App 扫码，已扫码，请在手机确认\n"); err != nil {
			return nil, err
		}
		select {
		case <-allowFinish:
			return fakeCredentials(), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	ts := httptest.NewServer(app.Handler())
	defer ts.Close()

	app.profileFn = func(context.Context, *smartedu.Credentials) (smartedu.Profile, error) {
		return smartedu.Profile{AvatarURL: "https://bdcs-file-1.ykt.cbern.com.cn/avatar.png"}, nil
	}
	initial := pollAuth(t, ts.URL, func(s authStatus) bool { return s.Login.Status == "idle" })
	encodedInitial, _ := json.Marshal(initial)
	if initial.LoggedIn || initial.User != nil || strings.Contains(string(encodedInitial), "token_path") || strings.Contains(string(encodedInitial), app.TokenPath()) {
		t.Fatalf("unexpected initial auth state: %+v", initial)
	}
	resp, err := http.Post(ts.URL+"/api/login", "application/json", bytes.NewBufferString(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	startBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login start status = %d, body=%s", resp.StatusCode, startBody)
	}
	scanned := pollAuth(t, ts.URL, func(s authStatus) bool { return s.Login.Status == "scanned" })
	if rendered.Load() == nil || renderErr != nil {
		t.Fatalf("QR was not rendered: %v", renderErr)
	}
	if !strings.HasPrefix(scanned.Login.QR, "data:image/png;base64,") || !strings.Contains(scanned.Login.Message, "已扫码") {
		t.Fatalf("QR/scanned state was not retained: %+v", scanned.Login)
	}
	encoded, _ := json.Marshal(scanned)
	for _, secret := range []string{"secret-ticket-value", "secret-access-token", "secret-mac-key"} {
		if strings.Contains(string(encoded), secret) || strings.Contains(string(startBody), secret) {
			t.Fatalf("auth API leaked %q", secret)
		}
	}
	// Starting a second login while this QR is live must not spawn a second flow.
	again, err := http.Post(ts.URL+"/api/login", "application/json", bytes.NewBufferString(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	again.Body.Close()
	if again.StatusCode != http.StatusConflict {
		t.Fatalf("second login start status = %d, want 409", again.StatusCode)
	}
	finish()
	done := pollAuth(t, ts.URL, func(s authStatus) bool { return s.Login.Status == "success" })
	if !done.LoggedIn || savedPath != app.TokenPath() || !strings.Contains(done.Login.Message, "已登录") {
		t.Fatalf("login did not save and report success: %+v, savedPath=%q", done, savedPath)
	}
	if done.Login.QR != "" {
		t.Fatal("successful login must drop the QR image")
	}
	if done.User == nil || done.User.AvatarURL != "https://bdcs-file-1.ykt.cbern.com.cn/avatar.png" {
		t.Fatalf("login did not expose only the whitelisted profile fields: %+v", done.User)
	}
	userJSON, _ := json.Marshal(done.User)
	if string(userJSON) != `{"avatar_url":"https://bdcs-file-1.ykt.cbern.com.cn/avatar.png"}` {
		t.Fatalf("user response should contain only avatar_url: %s", userJSON)
	}
}

func TestLogoutDeletesCredentialsAndClearsProfile(t *testing.T) {
	app := newTestApp(t, testState())
	app.loadFn = func(path string) (*smartedu.Credentials, error) {
		if _, err := os.Stat(path); err != nil {
			return nil, err
		}
		return fakeCredentials(), nil
	}
	app.profileFn = func(context.Context, *smartedu.Credentials) (smartedu.Profile, error) {
		return smartedu.Profile{AvatarURL: "https://bdcs-file-1.ykt.cbern.com.cn/avatar.png"}, nil
	}
	if err := os.WriteFile(app.TokenPath(), []byte(`{"fake":"credential"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(app.Handler())
	defer ts.Close()
	loggedIn := pollAuth(t, ts.URL, func(s authStatus) bool { return s.LoggedIn })
	if loggedIn.User == nil || loggedIn.User.AvatarURL != "https://bdcs-file-1.ykt.cbern.com.cn/avatar.png" {
		t.Fatalf("profile missing before logout: %+v", loggedIn)
	}
	encoded, _ := json.Marshal(loggedIn)
	for _, prohibited := range []string{"token_path", "secret-access-token", "secret-mac-key", "user-123", "real_name", "nickname", "mobile"} {
		if strings.Contains(string(encoded), prohibited) {
			t.Fatalf("auth status leaked %q: %s", prohibited, encoded)
		}
	}
	resp, err := http.Post(ts.URL+"/api/logout", "application/json", bytes.NewBufferString(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	logoutBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("logout status = %d, body=%s", resp.StatusCode, logoutBody)
	}
	if _, err := os.Stat(app.TokenPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("token file survived logout: %v", err)
	}
	loggedOut := pollAuth(t, ts.URL, func(s authStatus) bool { return !s.LoggedIn })
	if loggedOut.User != nil || loggedOut.Login.Status == "waiting" || strings.Contains(string(logoutBody), app.TokenPath()) {
		t.Fatalf("logout left login state or private path behind: %+v, body=%s", loggedOut, logoutBody)
	}
	// Logging out again is harmless and remains a POST-only operation.
	again, err := http.Post(ts.URL+"/api/logout", "application/json", bytes.NewBufferString(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	again.Body.Close()
	if again.StatusCode != http.StatusOK {
		t.Fatalf("second logout status = %d", again.StatusCode)
	}
	getResp, err := http.Get(ts.URL + "/api/logout")
	if err != nil {
		t.Fatal(err)
	}
	getResp.Body.Close()
	if getResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET logout status = %d, want 405", getResp.StatusCode)
	}
}

func TestDownloadRejectsProtectedItemsBeforeSideEffects(t *testing.T) {
	app := newTestApp(t, testState())
	app.loadFn = func(string) (*smartedu.Credentials, error) { return nil, os.ErrNotExist }
	var profileCalls atomic.Int32
	var downloadCalls atomic.Int32
	app.profileFn = func(context.Context, *smartedu.Credentials) (smartedu.Profile, error) {
		profileCalls.Add(1)
		return smartedu.Profile{}, nil
	}
	app.downloadFn = func(ctx context.Context, rawURL, outputPath, tokenPath string, client *http.Client) (smartedu.DownloadResult, error) {
		downloadCalls.Add(1)
		return smartedu.DownloadResult{}, nil
	}
	mixed := `{"items":[{"book_id":"` + firstBookID + `","version":"current"},{"book_id":"` + firstBookID + `","version":"v:1"}]}`
	assertBlocked := func(wantStatus int, wantCode string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:3210/api/download", strings.NewReader(mixed))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, req)
		var payload map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &payload)
		if rec.Code != wantStatus || payload["code"] != wantCode {
			t.Fatalf("preflight status=%d body=%s, want %d %s", rec.Code, rec.Body, wantStatus, wantCode)
		}
		if downloadCalls.Load() != 0 {
			t.Fatalf("blocked request reached downloader: download=%d", downloadCalls.Load())
		}
		if _, err := os.Stat(app.OutputDir()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("blocked request created output directory: %v", err)
		}
	}
	assertBlocked(http.StatusUnauthorized, "login_required")
	if profileCalls.Load() != 0 {
		t.Fatalf("missing login unexpectedly called profile: %d", profileCalls.Load())
	}
	app.loadFn = func(string) (*smartedu.Credentials, error) { return fakeCredentials(), nil }
	app.profileFn = func(context.Context, *smartedu.Credentials) (smartedu.Profile, error) {
		profileCalls.Add(1)
		return smartedu.Profile{}, smartedu.ErrUnauthorized
	}
	assertBlocked(http.StatusUnauthorized, "login_required")
	if profileCalls.Load() != 1 {
		t.Fatalf("expired credentials profile calls = %d, want 1", profileCalls.Load())
	}
	app.profileFn = func(context.Context, *smartedu.Credentials) (smartedu.Profile, error) {
		profileCalls.Add(1)
		return smartedu.Profile{}, errors.New("network unavailable")
	}
	assertBlocked(http.StatusServiceUnavailable, "auth_check_failed")
	if profileCalls.Load() != 2 {
		t.Fatalf("failed credentials profile calls = %d, want 2", profileCalls.Load())
	}
}

func TestPublicOnlyDownloadStillWorksWithoutLogin(t *testing.T) {
	app := newTestApp(t, testState())
	app.loadFn = func(string) (*smartedu.Credentials, error) { return nil, os.ErrNotExist }
	var profileCalls atomic.Int32
	app.profileFn = func(context.Context, *smartedu.Credentials) (smartedu.Profile, error) {
		profileCalls.Add(1)
		return smartedu.Profile{}, nil
	}
	var calls atomic.Int32
	app.downloadFn = func(ctx context.Context, rawURL, outputPath, tokenPath string, client *http.Client) (smartedu.DownloadResult, error) {
		calls.Add(1)
		body := []byte("public pdf stub")
		if err := os.WriteFile(outputPath, body, 0o644); err != nil {
			return smartedu.DownloadResult{}, err
		}
		return smartedu.DownloadResult{Path: outputPath, Bytes: int64(len(body)), SHA256: "abc", Authenticated: false}, nil
	}
	body := `{"items":[{"book_id":"` + firstBookID + `","version":"current"},{"book_id":"` + firstBookID + `","version":"v:99"}]}`
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:3210/api/download", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || profileCalls.Load() != 0 || calls.Load() != 1 {
		t.Fatalf("public-only status=%d profile=%d downloads=%d body=%s", rec.Code, profileCalls.Load(), calls.Load(), rec.Body)
	}
	var result struct {
		Results []downloadOutcome `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || len(result.Results) != 2 || !result.Results[0].OK || result.Results[1].OK {
		t.Fatalf("unexpected public-only result: %+v, %v", result, err)
	}
}

func TestQRLoginExpiryIsReported(t *testing.T) {
	app := newTestApp(t, testState())
	app.loadFn = func(string) (*smartedu.Credentials, error) { return nil, os.ErrNotExist }
	var saved atomic.Bool
	app.saveFn = func(path string, creds *smartedu.Credentials) error {
		saved.Store(true)
		return errors.New("must not save")
	}
	app.loginFn = func(ctx context.Context, opts smartedu.LoginOptions) (*smartedu.Credentials, error) {
		if err := opts.RenderQR("https://example.test/official/login?ticket=ephemeral"); err != nil {
			return nil, err
		}
		return nil, smartedu.ErrQRExpired
	}
	ts := httptest.NewServer(app.Handler())
	defer ts.Close()
	resp, err := http.Post(ts.URL+"/api/login", "application/json", bytes.NewBufferString(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	expired := pollAuth(t, ts.URL, func(s authStatus) bool { return s.Login.Status == "expired" })
	if expired.Login.QR != "" || !strings.Contains(expired.Login.Message, "过期") || saved.Load() {
		t.Fatalf("bad expiry state: %+v, saved=%v", expired, saved.Load())
	}
}

func TestEmbeddedUIAndCSP(t *testing.T) {
	app := newTestApp(t, testState())
	ts := httptest.NewServer(app.Handler())
	defer ts.Close()
	for _, tc := range []struct {
		path, contentType, want string
	}{
		{"/", "text/html", "课本索引"},
		{"/app.js", "text/javascript", "/api/catalog"},
		{"/style.css", "text/css", "--ink"},
		{"/favicon.svg", "image/svg+xml", "<svg"},
	} {
		resp, err := http.Get(ts.URL + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), tc.contentType) || !strings.Contains(string(body), tc.want) {
			t.Errorf("%s: status=%d type=%q missing %q", tc.path, resp.StatusCode, resp.Header.Get("Content-Type"), tc.want)
		}
		csp := resp.Header.Get("Content-Security-Policy")
		if !strings.Contains(csp, "script-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") || resp.Header.Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("%s: weak headers CSP=%q Referrer-Policy=%q", tc.path, csp, resp.Header.Get("Referrer-Policy"))
		}
	}
	resp, err := http.Get(ts.URL + "/assets")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown path status=%d, want 404", resp.StatusCode)
	}
}
