package smartedu

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCredentialExpiryUsesServerClock(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	creds := &Credentials{
		Token:  map[string]any{"access_token": "a", "mac_key": "m", "expires_at": float64(now.Add(time.Hour).UnixMilli())},
		DiffMS: 10 * time.Minute.Milliseconds(),
	}
	expired, known := creds.ExpiresWithin(now.Add(55*time.Minute), 2*time.Minute)
	if !known || !expired {
		t.Fatalf("expires within = (%v, %v), want (true, true)", expired, known)
	}
	expired, known = creds.ExpiresWithin(now.Add(45*time.Minute), 2*time.Minute)
	if !known || expired {
		t.Fatalf("expires within = (%v, %v), want (false, true)", expired, known)
	}
	legacy := &Credentials{Token: map[string]any{"access_token": "a", "mac_key": "m"}}
	if expired, known := legacy.ExpiresWithin(now, time.Minute); known || expired {
		t.Fatalf("legacy token expiry = (%v, %v), want unknown", expired, known)
	}
}

func TestRefreshCredentialsRotatesTokenAndClock(t *testing.T) {
	now := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	serverTime := now.Add(7 * time.Second).Format("2006-01-02T15:04:05.000-0700")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1.1/tokens/refresh-old/actions/refresh" {
			t.Errorf("unexpected refresh request: %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-ND-AUTH") != "" {
			t.Errorf("refresh must not need an access-token Authorization header")
		}
		if r.Header.Get("SDP-APP-ID") != profileAppID || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("missing official SDK headers: %+v", r.Header)
		}
		if body, err := io.ReadAll(r.Body); err != nil || strings.TrimSpace(string(body)) != "{}" {
			t.Errorf("read body: %v", err)
		}
		_, _ = io.WriteString(w, `{
			"access_token":"access-new","mac_key":"mac-new","refresh_token":"refresh-new",
			"user_id":"user-xyz","account_id":"123456789","expires_at":1800000060000,
			"server_time":"`+serverTime+`"
		}`)
	}))
	defer server.Close()
	client := NewClient()
	client.GatewayBaseURL = server.URL
	client.HTTP = server.Client()
	client.Now = func() time.Time { return now }
	old := &Credentials{
		Token: map[string]any{
			"access_token": "access-old", "mac_key": "mac-old", "refresh_token": "refresh-old",
			"user_id": "user-xyz", "account_id": "123456789",
		},
		DiffMS: 0,
	}
	next, err := client.RefreshCredentials(context.Background(), old)
	if err != nil {
		t.Fatal(err)
	}
	if next.AccessToken() != "access-new" || next.MacKey() != "mac-new" || next.RefreshToken() != "refresh-new" {
		t.Fatalf("refreshed credentials = %+v", next.Token)
	}
	if next.UserID() != "user-xyz" || next.DiffMS != 7000 || next.SavedAt == "" {
		t.Fatalf("refreshed metadata = user %q diff %d saved %q", next.UserID(), next.DiffMS, next.SavedAt)
	}
	if old.AccessToken() != "access-old" || old.RefreshToken() != "refresh-old" {
		t.Fatalf("old credentials were mutated")
	}
	if _, ok := next.ExpiresAt(); !ok {
		t.Fatalf("new expires_at was not retained")
	}
}

func TestRefreshCredentialsPreservesRefreshTokenWhenNotRotated(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"access-new","mac_key":"mac-new","user_id":"user-xyz","expires_at":1800000060000}`)
	}))
	defer server.Close()
	client := NewClient()
	client.GatewayBaseURL = server.URL
	client.HTTP = server.Client()
	old := &Credentials{
		Token:  map[string]any{"access_token": "old", "mac_key": "old", "refresh_token": "refresh-still-valid", "user_id": "user-xyz"},
		DiffMS: 1234,
	}
	next, err := client.RefreshCredentials(context.Background(), old)
	if err != nil {
		t.Fatal(err)
	}
	if next.RefreshToken() != "refresh-still-valid" || next.UserID() != "user-xyz" || next.DiffMS != 1234 {
		t.Fatalf("preserved credentials = %+v, diff %d", next.Token, next.DiffMS)
	}
}

func TestRefreshCredentialsDefinitiveRejection(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"code":"UC/AUTH_INVALID_TOKEN","message":"无效的授权令牌(请登录)"}`)
	}))
	defer server.Close()
	client := NewClient()
	client.GatewayBaseURL = server.URL
	client.HTTP = server.Client()
	old := &Credentials{Token: map[string]any{"access_token": "a", "mac_key": "m", "refresh_token": "must-not-leak"}}
	_, err := client.RefreshCredentials(context.Background(), old)
	if !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("error = %v, want ErrLoginRequired", err)
	}
	if strings.Contains(err.Error(), "must-not-leak") {
		t.Fatalf("error leaked refresh token: %v", err)
	}
	if _, err := client.RefreshCredentials(context.Background(), &Credentials{Token: map[string]any{"access_token": "a", "mac_key": "m"}}); !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("missing refresh token error = %v, want ErrLoginRequired", err)
	}
}

func TestRefreshCredentialsTemporaryFailuresDoNotRequireRelogin(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"code":"UC/SERVER_ERROR","message":"请稍后重试"}`)
			}))
			defer server.Close()
			client := NewClient()
			client.GatewayBaseURL = server.URL
			client.HTTP = server.Client()
			old := &Credentials{Token: map[string]any{"access_token": "a", "mac_key": "m", "refresh_token": "secret-refresh"}}
			_, err := client.RefreshCredentials(context.Background(), old)
			if err == nil || errors.Is(err, ErrLoginRequired) {
				t.Fatalf("temporary error = %v, must not be ErrLoginRequired", err)
			}
			if strings.Contains(err.Error(), "secret-refresh") {
				t.Fatalf("error leaked refresh token: %v", err)
			}
		})
	}
	t.Run("network", func(t *testing.T) {
		client := NewClient()
		client.GatewayBaseURL = "http://127.0.0.1:1"
		client.HTTP = &http.Client{Timeout: 2 * time.Second}
		old := &Credentials{Token: map[string]any{"access_token": "a", "mac_key": "m", "refresh_token": "secret-refresh"}}
		_, err := client.RefreshCredentials(context.Background(), old)
		if err == nil || errors.Is(err, ErrLoginRequired) {
			t.Fatalf("network error = %v, must not be ErrLoginRequired", err)
		}
		if strings.Contains(err.Error(), "secret-refresh") || strings.Contains(err.Error(), "/v1.1/tokens/") {
			t.Fatalf("transport error leaked refresh URL: %v", err)
		}
	})
}

func TestRefreshCredentialsRejectsInvalidResponseWithoutClearingLogin(t *testing.T) {
	for _, body := range []string{`{"access_token":"only"}`, `{"access_token":"new","mac_key":"new","user_id":"someone-else"}`, `not json`} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, body)
		}))
		client := NewClient()
		client.GatewayBaseURL = server.URL
		client.HTTP = server.Client()
		old := &Credentials{Token: map[string]any{"access_token": "a", "mac_key": "m", "refresh_token": "r", "user_id": "user-xyz"}}
		_, err := client.RefreshCredentials(context.Background(), old)
		server.Close()
		if err == nil || errors.Is(err, ErrLoginRequired) {
			t.Fatalf("invalid response %q error = %v, must stay temporary", body, err)
		}
	}
}

func TestDownloadAuthRejectedOnlyForAuthStatuses(t *testing.T) {
	if !DownloadAuthRejected(&downloadStatusError{Status: http.StatusUnauthorized}) || !DownloadAuthRejected(ErrUnauthorized) {
		t.Fatal("401/auth rejection was not detected")
	}
	if DownloadAuthRejected(&downloadStatusError{Status: http.StatusNotFound}) || DownloadAuthRejected(errors.New("offline")) {
		t.Fatal("non-auth error was misclassified")
	}
}
