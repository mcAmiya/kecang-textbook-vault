package localapp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"textbook-sync/internal/smartedu"
)

type memoryCredentialStore struct {
	mu          sync.Mutex
	creds       *smartedu.Credentials
	saves       int
	removeCalls int
}

func cloneCredentials(in *smartedu.Credentials) *smartedu.Credentials {
	if in == nil {
		return nil
	}
	out := &smartedu.Credentials{DiffMS: in.DiffMS, SavedAt: in.SavedAt, Token: make(map[string]any, len(in.Token))}
	for k, v := range in.Token {
		out.Token[k] = v
	}
	return out
}

func (s *memoryCredentialStore) load(string) (*smartedu.Credentials, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.creds == nil {
		return nil, os.ErrNotExist
	}
	return cloneCredentials(s.creds), nil
}

func (s *memoryCredentialStore) save(_ string, creds *smartedu.Credentials) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.creds = cloneCredentials(creds)
	s.saves++
	return nil
}

func (s *memoryCredentialStore) remove(string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeCalls++
	if s.creds == nil {
		return os.ErrNotExist
	}
	s.creds = nil
	return nil
}

func (s *memoryCredentialStore) current() *smartedu.Credentials {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneCredentials(s.creds)
}

func (s *memoryCredentialStore) saveCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saves
}

func sessionTestCreds(access, mac, refresh, user string, expires time.Time) *smartedu.Credentials {
	token := map[string]any{"access_token": access, "mac_key": mac, "user_id": user}
	if refresh != "" {
		token["refresh_token"] = refresh
	}
	if !expires.IsZero() {
		token["expires_at"] = float64(expires.UnixMilli())
	}
	return &smartedu.Credentials{Token: token}
}

func installSessionStore(app *App, store *memoryCredentialStore, now time.Time) {
	app.loadFn = store.load
	app.saveFn = store.save
	app.removeFn = store.remove
	app.nowFn = func() time.Time { return now }
}

func appRequest(t *testing.T, app *App, method, path, body string) (*httptest.ResponseRecorder, []byte) {
	t.Helper()
	req := httptest.NewRequest(method, "http://127.0.0.1:3210"+path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, req)
	return rec, rec.Body.Bytes()
}

func decodeAuthStatus(t *testing.T, body []byte) authStatus {
	t.Helper()
	var status authStatus
	if err := json.Unmarshal(body, &status); err != nil {
		t.Fatalf("decode auth status: %v, body=%s", err, body)
	}
	return status
}

func TestAuthStatusRefreshesExpiredTokenAndPersistsIt(t *testing.T) {
	app := newTestApp(t, testState())
	now := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	store := &memoryCredentialStore{creds: sessionTestCreds("access-old", "mac-old", "refresh-old", "user-123", now.Add(-time.Minute))}
	installSessionStore(app, store, now)
	var refreshes, profiles atomic.Int32
	app.refreshFn = func(_ context.Context, old *smartedu.Credentials) (*smartedu.Credentials, error) {
		refreshes.Add(1)
		if old.AccessToken() != "access-old" || old.RefreshToken() != "refresh-old" {
			return nil, errors.New("unexpected old credential")
		}
		return sessionTestCreds("access-new", "mac-new", "refresh-new", "user-123", now.Add(time.Hour)), nil
	}
	app.profileFn = func(_ context.Context, creds *smartedu.Credentials) (smartedu.Profile, error) {
		profiles.Add(1)
		if creds.AccessToken() != "access-new" || creds.MacKey() != "mac-new" {
			return smartedu.Profile{}, smartedu.ErrUnauthorized
		}
		return smartedu.Profile{AvatarURL: "https://example.test/avatar.png"}, nil
	}
	rec, body := appRequest(t, app, http.MethodGet, "/api/auth/status", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status code = %d", rec.Code)
	}
	status := decodeAuthStatus(t, body)
	if !status.LoggedIn || status.CheckFailed || status.ReauthRequired || status.User == nil || status.User.AvatarURL == "" {
		t.Fatalf("status after refresh = %+v", status)
	}
	if refreshes.Load() != 1 || profiles.Load() != 1 || store.saveCount() != 1 {
		t.Fatalf("calls refresh=%d profile=%d saves=%d", refreshes.Load(), profiles.Load(), store.saveCount())
	}
	saved := store.current()
	if saved == nil || saved.AccessToken() != "access-new" || saved.MacKey() != "mac-new" || saved.RefreshToken() != "refresh-new" {
		t.Fatalf("saved refreshed credentials = %+v", saved)
	}
	for _, secret := range []string{"access-old", "access-new", "mac-old", "mac-new", "refresh-old", "refresh-new", "secret-mac"} {
		if strings.Contains(string(body), secret) {
			t.Fatalf("auth status leaked credential %q: %s", secret, body)
		}
	}
}

func TestAuthStatusReactiveRefreshAfterProfile401(t *testing.T) {
	app := newTestApp(t, testState())
	now := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	store := &memoryCredentialStore{creds: sessionTestCreds("access-old", "mac-old", "refresh-old", "user-123", time.Time{})}
	installSessionStore(app, store, now)
	var refreshes, profiles atomic.Int32
	app.profileFn = func(_ context.Context, creds *smartedu.Credentials) (smartedu.Profile, error) {
		profiles.Add(1)
		switch creds.AccessToken() {
		case "access-new":
			return smartedu.Profile{AvatarURL: "https://example.test/avatar.png"}, nil
		case "access-old":
			return smartedu.Profile{}, smartedu.ErrUnauthorized
		default:
			return smartedu.Profile{}, errors.New("unexpected token")
		}
	}
	app.refreshFn = func(context.Context, *smartedu.Credentials) (*smartedu.Credentials, error) {
		refreshes.Add(1)
		return sessionTestCreds("access-new", "mac-new", "refresh-new", "user-123", time.Time{}), nil
	}
	_, body := appRequest(t, app, http.MethodGet, "/api/auth/status", "")
	status := decodeAuthStatus(t, body)
	if !status.LoggedIn || status.ReauthRequired || status.CheckFailed {
		t.Fatalf("status = %+v", status)
	}
	if refreshes.Load() != 1 || profiles.Load() != 2 || store.current().AccessToken() != "access-new" {
		t.Fatalf("refreshes=%d profiles=%d creds=%+v", refreshes.Load(), profiles.Load(), store.current())
	}
}

func TestAuthStatusInvalidRefreshRequiresQRReLoginOnce(t *testing.T) {
	app := newTestApp(t, testState())
	now := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	store := &memoryCredentialStore{creds: sessionTestCreds("access-old", "mac-old", "refresh-old", "user-123", now.Add(-time.Hour))}
	installSessionStore(app, store, now)
	var refreshes atomic.Int32
	app.refreshFn = func(context.Context, *smartedu.Credentials) (*smartedu.Credentials, error) {
		refreshes.Add(1)
		return nil, smartedu.ErrLoginRequired
	}
	app.profileFn = func(context.Context, *smartedu.Credentials) (smartedu.Profile, error) {
		t.Fatal("expired token must be refreshed before profile is called")
		return smartedu.Profile{}, nil
	}
	_, body := appRequest(t, app, http.MethodGet, "/api/auth/status", "")
	status := decodeAuthStatus(t, body)
	if status.LoggedIn || !status.ReauthRequired || status.CheckFailed || status.Login.Status != "expired" || !strings.Contains(status.Login.Message, "重新扫码") {
		t.Fatalf("reauth status = %+v", status)
	}
	if store.current() != nil || store.removeCalls != 1 || refreshes.Load() != 1 {
		t.Fatalf("invalid credential was not retired exactly once: creds=%+v removes=%d refreshes=%d", store.current(), store.removeCalls, refreshes.Load())
	}
	// The rejected token was removed, so subsequent status polls remain in the
	// explicit re-login state without hammering the official refresh endpoint.
	_, body = appRequest(t, app, http.MethodGet, "/api/auth/status", "")
	status = decodeAuthStatus(t, body)
	if status.LoggedIn || !status.ReauthRequired || status.Login.Status != "expired" || refreshes.Load() != 1 {
		t.Fatalf("repeated status = %+v, refreshes=%d", status, refreshes.Load())
	}
}

func TestAuthStatusTemporaryRefreshFailureKeepsCredentials(t *testing.T) {
	app := newTestApp(t, testState())
	now := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	store := &memoryCredentialStore{creds: sessionTestCreds("access-old", "mac-old", "refresh-old", "user-123", now.Add(-time.Minute))}
	installSessionStore(app, store, now)
	app.refreshFn = func(context.Context, *smartedu.Credentials) (*smartedu.Credentials, error) {
		return nil, errors.New("官方登录续期暂时不可用（HTTP 503）")
	}
	app.profileFn = func(context.Context, *smartedu.Credentials) (smartedu.Profile, error) {
		t.Fatal("profile must not be called when token refresh is temporarily unavailable")
		return smartedu.Profile{}, nil
	}
	_, body := appRequest(t, app, http.MethodGet, "/api/auth/status", "")
	status := decodeAuthStatus(t, body)
	if status.LoggedIn || !status.CheckFailed || status.ReauthRequired || status.Login.Status != "idle" {
		t.Fatalf("temporary failure status = %+v", status)
	}
	if store.current() == nil || store.removeCalls != 0 {
		t.Fatalf("temporary failure must not delete credentials")
	}
	// Recovery on a later poll uses the same retained refresh token.
	app.refreshFn = func(context.Context, *smartedu.Credentials) (*smartedu.Credentials, error) {
		return sessionTestCreds("access-new", "mac-new", "refresh-new", "user-123", now.Add(time.Hour)), nil
	}
	app.profileFn = func(context.Context, *smartedu.Credentials) (smartedu.Profile, error) {
		return smartedu.Profile{AvatarURL: "https://example.test/avatar.png"}, nil
	}
	_, body = appRequest(t, app, http.MethodGet, "/api/auth/status", "")
	status = decodeAuthStatus(t, body)
	if !status.LoggedIn || status.CheckFailed || status.ReauthRequired || status.User == nil {
		t.Fatalf("status after recovery = %+v", status)
	}
	if store.current() == nil || store.current().AccessToken() != "access-new" {
		t.Fatalf("recovered credentials = %+v", store.current())
	}
}

func TestAuthStatusExpiredWithoutRefreshTokenRequiresReLogin(t *testing.T) {
	app := newTestApp(t, testState())
	now := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	store := &memoryCredentialStore{creds: sessionTestCreds("access-old", "mac-old", "", "user-123", now.Add(-time.Minute))}
	installSessionStore(app, store, now)
	app.refreshFn = func(context.Context, *smartedu.Credentials) (*smartedu.Credentials, error) {
		t.Fatal("refresh endpoint must not be called without a refresh token")
		return nil, nil
	}
	app.profileFn = func(context.Context, *smartedu.Credentials) (smartedu.Profile, error) {
		t.Fatal("profile must not be called for an expired token without refresh")
		return smartedu.Profile{}, nil
	}
	_, body := appRequest(t, app, http.MethodGet, "/api/auth/status", "")
	status := decodeAuthStatus(t, body)
	if !status.ReauthRequired || status.LoggedIn || store.current() != nil {
		t.Fatalf("status = %+v, creds=%+v", status, store.current())
	}
}

func TestConcurrentAuthStatusUsesSingleRefresh(t *testing.T) {
	app := newTestApp(t, testState())
	now := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	store := &memoryCredentialStore{creds: sessionTestCreds("access-old", "mac-old", "refresh-old", "user-123", now.Add(-time.Minute))}
	installSessionStore(app, store, now)
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var refreshes, profiles atomic.Int32
	app.refreshFn = func(context.Context, *smartedu.Credentials) (*smartedu.Credentials, error) {
		refreshes.Add(1)
		once.Do(func() { close(started) })
		<-release
		return sessionTestCreds("access-new", "mac-new", "refresh-new", "user-123", now.Add(time.Hour)), nil
	}
	app.profileFn = func(_ context.Context, creds *smartedu.Credentials) (smartedu.Profile, error) {
		profiles.Add(1)
		if creds.AccessToken() != "access-new" {
			return smartedu.Profile{}, smartedu.ErrUnauthorized
		}
		return smartedu.Profile{AvatarURL: "https://example.test/avatar.png"}, nil
	}
	const workers = 8
	var wg sync.WaitGroup
	statuses := make(chan authStatus, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec, body := appRequest(t, app, http.MethodGet, "/api/auth/status", "")
			if rec.Code != http.StatusOK {
				statuses <- authStatus{CheckFailed: true}
				return
			}
			var status authStatus
			if err := json.Unmarshal(body, &status); err != nil {
				statuses <- authStatus{CheckFailed: true}
				return
			}
			statuses <- status
		}()
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh did not start")
	}
	// Let the other polls queue behind the in-flight refresh before releasing it.
	time.Sleep(80 * time.Millisecond)
	close(release)
	wg.Wait()
	close(statuses)
	for status := range statuses {
		if !status.LoggedIn || status.CheckFailed || status.ReauthRequired {
			t.Fatalf("concurrent status = %+v", status)
		}
	}
	if refreshes.Load() != 1 || store.saveCount() != 1 || profiles.Load() != workers {
		t.Fatalf("refreshes=%d saves=%d profiles=%d", refreshes.Load(), store.saveCount(), profiles.Load())
	}
	if current := store.current(); current == nil || current.AccessToken() != "access-new" || current.RefreshToken() != "refresh-new" {
		t.Fatalf("stored credentials = %+v", current)
	}
}

func TestStaleRefreshRejectionAfterLogoutDoesNotMarkReauth(t *testing.T) {
	app := newTestApp(t, testState())
	now := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	store := &memoryCredentialStore{creds: sessionTestCreds("access-old", "mac-old", "refresh-old", "user-123", now.Add(-time.Minute))}
	installSessionStore(app, store, now)
	started := make(chan struct{})
	release := make(chan struct{})
	app.refreshFn = func(context.Context, *smartedu.Credentials) (*smartedu.Credentials, error) {
		close(started)
		<-release
		return nil, smartedu.ErrLoginRequired
	}
	app.profileFn = func(context.Context, *smartedu.Credentials) (smartedu.Profile, error) {
		t.Fatal("profile must not be called in this stale-refresh test")
		return smartedu.Profile{}, nil
	}
	done := make(chan authStatus, 1)
	go func() {
		_, body := appRequest(t, app, http.MethodGet, "/api/auth/status", "")
		var status authStatus
		if err := json.Unmarshal(body, &status); err != nil {
			status.CheckFailed = true
		}
		done <- status
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh did not start")
	}
	rec, body := appRequest(t, app, http.MethodPost, "/api/logout", "{}")
	if rec.Code != http.StatusOK {
		t.Fatalf("logout status = %d body=%s", rec.Code, body)
	}
	close(release)
	var status authStatus
	select {
	case status = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stale auth request did not finish")
	}
	if status.LoggedIn || status.CheckFailed || status.ReauthRequired || status.Login.Status != "idle" {
		t.Fatalf("logout was overwritten by a stale refresh: %+v", status)
	}
	if store.current() != nil {
		t.Fatalf("logout credentials were recreated: %+v", store.current())
	}
}

func TestDownloadPreflightRefreshesExpiredCredentialsAndSucceeds(t *testing.T) {
	app := newTestApp(t, testState())
	now := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	store := &memoryCredentialStore{creds: sessionTestCreds("access-old", "mac-old", "refresh-old", "user-123", now.Add(-time.Minute))}
	installSessionStore(app, store, now)
	app.refreshFn = func(context.Context, *smartedu.Credentials) (*smartedu.Credentials, error) {
		return sessionTestCreds("access-new", "mac-new", "refresh-new", "user-123", now.Add(time.Hour)), nil
	}
	var downloads atomic.Int32
	app.profileFn = func(_ context.Context, creds *smartedu.Credentials) (smartedu.Profile, error) {
		if creds.AccessToken() != "access-new" || creds.MacKey() != "mac-new" {
			return smartedu.Profile{}, smartedu.ErrUnauthorized
		}
		return smartedu.Profile{}, nil
	}
	app.downloadFn = func(_ context.Context, rawURL, outputPath, tokenPath string, _ *http.Client) (smartedu.DownloadResult, error) {
		downloads.Add(1)
		if strings.Contains(rawURL, "current.pdf") {
			t.Errorf("history request used current URL")
		}
		if store.current() == nil || store.current().AccessToken() != "access-new" {
			t.Errorf("download ran before refreshed credential was persisted")
		}
		return smartedu.DownloadResult{Path: outputPath, Bytes: 42, SHA256: "abc", Authenticated: true}, nil
	}
	body := `{"items":[{"book_id":"` + firstBookID + `","version":"v:1"}]}`
	rec, raw := appRequest(t, app, http.MethodPost, "/api/download", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("download status = %d body=%s", rec.Code, raw)
	}
	var payload struct {
		OutDir  string            `json:"out_dir"`
		Results []downloadOutcome `json:"results"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Results) != 1 || !payload.Results[0].OK || !payload.Results[0].Authenticated || downloads.Load() != 1 {
		t.Fatalf("download payload = %+v, downloads=%d", payload, downloads.Load())
	}
	if store.current().RefreshToken() != "refresh-new" || store.saveCount() != 1 {
		t.Fatalf("refreshed credential was not saved: %+v saves=%d", store.current(), store.saveCount())
	}
}

func TestDownloadPreflightTemporaryRefreshFailureHasNoSideEffects(t *testing.T) {
	app := newTestApp(t, testState())
	now := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	store := &memoryCredentialStore{creds: sessionTestCreds("access-old", "mac-old", "refresh-old", "user-123", now.Add(-time.Minute))}
	installSessionStore(app, store, now)
	app.refreshFn = func(context.Context, *smartedu.Credentials) (*smartedu.Credentials, error) {
		return nil, errors.New("官方登录续期暂时不可用（HTTP 503）")
	}
	app.profileFn = func(context.Context, *smartedu.Credentials) (smartedu.Profile, error) {
		t.Fatal("profile must not be called when refresh is unavailable")
		return smartedu.Profile{}, nil
	}
	app.downloadFn = func(context.Context, string, string, string, *http.Client) (smartedu.DownloadResult, error) {
		t.Fatal("downloader reached despite temporary auth failure")
		return smartedu.DownloadResult{}, nil
	}
	body := `{"items":[{"book_id":"` + firstBookID + `","version":"v:1"}]}`
	rec, raw := appRequest(t, app, http.MethodPost, "/api/download", body)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(string(raw), `"code":"auth_check_failed"`) {
		t.Fatalf("preflight status=%d body=%s", rec.Code, raw)
	}
	if _, err := os.Stat(app.OutputDir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary auth failure created output directory: %v", err)
	}
	if store.current() == nil || store.removeCalls != 0 {
		t.Fatal("temporary auth failure retired the credential")
	}
}

func TestDownloadMidBatchAuthRejectionRefreshesAndRetriesOnce(t *testing.T) {
	app := newTestApp(t, testState())
	now := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	store := &memoryCredentialStore{creds: sessionTestCreds("access-old", "mac-old", "refresh-old", "user-123", time.Time{})}
	installSessionStore(app, store, now)
	var refreshes, profiles, downloads atomic.Int32
	app.refreshFn = func(context.Context, *smartedu.Credentials) (*smartedu.Credentials, error) {
		refreshes.Add(1)
		return sessionTestCreds("access-new", "mac-new", "refresh-new", "user-123", time.Time{}), nil
	}
	app.profileFn = func(_ context.Context, creds *smartedu.Credentials) (smartedu.Profile, error) {
		profiles.Add(1)
		switch creds.AccessToken() {
		case "access-old":
			// First call is the preflight; by the second check the token has
			// just expired on the official server.
			if profiles.Load() == 1 {
				return smartedu.Profile{}, nil
			}
			return smartedu.Profile{}, smartedu.ErrUnauthorized
		case "access-new":
			return smartedu.Profile{}, nil
		default:
			return smartedu.Profile{}, smartedu.ErrUnauthorized
		}
	}
	app.downloadFn = func(_ context.Context, _ string, outputPath, _ string, _ *http.Client) (smartedu.DownloadResult, error) {
		downloads.Add(1)
		if downloads.Load() == 1 {
			return smartedu.DownloadResult{}, smartedu.ErrUnauthorized
		}
		if store.current() == nil || store.current().AccessToken() != "access-new" {
			return smartedu.DownloadResult{}, errors.New("retry used a stale token")
		}
		return smartedu.DownloadResult{Path: outputPath, Bytes: 64, SHA256: "saved", Authenticated: true}, nil
	}
	body := `{"items":[{"book_id":"` + firstBookID + `","version":"v:1"}]}`
	rec, raw := appRequest(t, app, http.MethodPost, "/api/download", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("download status=%d body=%s", rec.Code, raw)
	}
	var payload struct {
		Results []downloadOutcome `json:"results"`
		Reauth  bool              `json:"reauth_required"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Results) != 1 || !payload.Results[0].OK || payload.Reauth {
		t.Fatalf("download payload=%+v", payload)
	}
	if refreshes.Load() != 1 || downloads.Load() != 2 || profiles.Load() != 3 {
		t.Fatalf("refreshes=%d downloads=%d profiles=%d", refreshes.Load(), downloads.Load(), profiles.Load())
	}
}

func TestDownloadMidBatchPermanentRejectionPromptsReLoginAndStops(t *testing.T) {
	app := newTestApp(t, testState())
	now := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	store := &memoryCredentialStore{creds: sessionTestCreds("access-old", "mac-old", "refresh-old", "user-123", time.Time{})}
	installSessionStore(app, store, now)
	var refreshes, downloads atomic.Int32
	app.refreshFn = func(context.Context, *smartedu.Credentials) (*smartedu.Credentials, error) {
		refreshes.Add(1)
		return nil, smartedu.ErrLoginRequired
	}
	app.profileFn = func(_ context.Context, creds *smartedu.Credentials) (smartedu.Profile, error) {
		if creds.AccessToken() == "access-old" {
			// The preflight call succeeds, the post-401 check rejects it.
			if downloads.Load() == 0 {
				return smartedu.Profile{}, nil
			}
			return smartedu.Profile{}, smartedu.ErrUnauthorized
		}
		return smartedu.Profile{}, nil
	}
	app.downloadFn = func(context.Context, string, string, string, *http.Client) (smartedu.DownloadResult, error) {
		downloads.Add(1)
		return smartedu.DownloadResult{}, smartedu.ErrUnauthorized
	}
	body := `{"items":[{"book_id":"` + firstBookID + `","version":"v:1"},{"book_id":"` + firstBookID + `","version":"v:1"}]}`
	rec, raw := appRequest(t, app, http.MethodPost, "/api/download", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("download status=%d body=%s", rec.Code, raw)
	}
	var payload struct {
		Results []downloadOutcome `json:"results"`
		Reauth  bool              `json:"reauth_required"`
		AuthErr string            `json:"auth_error"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	if !payload.Reauth || !strings.Contains(payload.AuthErr, "重新扫码") || len(payload.Results) != 0 {
		t.Fatalf("payload=%+v body=%s", payload, raw)
	}
	if refreshes.Load() != 1 || downloads.Load() != 1 {
		t.Fatalf("refreshes=%d downloads=%d", refreshes.Load(), downloads.Load())
	}
	if store.current() != nil || store.removeCalls != 1 {
		t.Fatalf("rejected credentials survived: store=%+v removes=%d", store.current(), store.removeCalls)
	}
}

func TestQRLoginAfterReauthPromptClearsReauthState(t *testing.T) {
	app := newTestApp(t, testState())
	now := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	store := &memoryCredentialStore{creds: sessionTestCreds("access-old", "mac-old", "refresh-old", "user-123", now.Add(-time.Hour))}
	installSessionStore(app, store, now)
	app.refreshFn = func(context.Context, *smartedu.Credentials) (*smartedu.Credentials, error) {
		return nil, smartedu.ErrLoginRequired
	}
	app.profileFn = func(context.Context, *smartedu.Credentials) (smartedu.Profile, error) {
		return smartedu.Profile{AvatarURL: "https://example.test/new-avatar.png"}, nil
	}
	_, body := appRequest(t, app, http.MethodGet, "/api/auth/status", "")
	status := decodeAuthStatus(t, body)
	if !status.ReauthRequired || store.current() != nil {
		t.Fatalf("expected reauth state, got %+v", status)
	}
	app.loginFn = func(context.Context, smartedu.LoginOptions) (*smartedu.Credentials, error) {
		return sessionTestCreds("access-fresh", "mac-fresh", "refresh-fresh", "user-123", now.Add(time.Hour)), nil
	}
	rec, raw := appRequest(t, app, http.MethodPost, "/api/login", `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("login start=%d body=%s", rec.Code, raw)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, body = appRequest(t, app, http.MethodGet, "/api/auth/status", "")
		status = decodeAuthStatus(t, body)
		if status.LoggedIn {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("QR login did not clear reauth state: %+v", status)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if status.ReauthRequired || status.CheckFailed || status.Login.Status != "success" {
		t.Fatalf("status after new login = %+v", status)
	}
	if current := store.current(); current == nil || current.AccessToken() != "access-fresh" || current.RefreshToken() != "refresh-fresh" {
		t.Fatalf("credentials after new login = %+v", current)
	}
}
