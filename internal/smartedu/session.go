package smartedu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrLoginRequired means the official server definitively rejected the saved
// login and no automatic recovery is possible. The caller must ask the user to
// scan the official QR code again. Temporary network and server failures are
// deliberately not wrapped with this error.
var ErrLoginRequired = errors.New("官方登录已过期或已失效，请重新扫码登录")

// RefreshToken returns the refresh token issued by the official QR login.
// It must never be logged or exposed to the browser.
func (c *Credentials) RefreshToken() string {
	if c == nil {
		return ""
	}
	value, _ := c.Token["refresh_token"].(string)
	return strings.TrimSpace(value)
}

// ExpiresAt reports the absolute access-token expiry supplied by UC. The
// returned time is a server-clock instant, not adjusted for local clock skew.
func (c *Credentials) ExpiresAt() (time.Time, bool) {
	if c == nil {
		return time.Time{}, false
	}
	raw, ok := c.Token["expires_at"]
	if !ok {
		return time.Time{}, false
	}
	if millis, ok := int64Value(raw); ok && millis > 0 {
		return time.UnixMilli(millis), true
	}
	if text, ok := raw.(string); ok {
		if parsed, ok := parseServerTime(text); ok {
			return parsed, true
		}
	}
	return time.Time{}, false
}

// ExpiresWithin applies the official SDK's clock rule: expires_at is compared
// against local time plus the server-time offset captured by the QR login.
// Unknown expiry is not treated as expired; the official server remains the
// authority and a 401/403 response will trigger one refresh attempt.
func (c *Credentials) ExpiresWithin(now time.Time, leeway time.Duration) (bool, bool) {
	expires, ok := c.ExpiresAt()
	if !ok {
		return false, false
	}
	serverNow := now.UnixMilli() + c.DiffMS
	return expires.UnixMilli() <= serverNow+leeway.Milliseconds(), true
}

func identityValue(value any) string {
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v)
	case json.Number:
		return v.String()
	case float64:
		return fmt.Sprintf("%.0f", v)
	default:
		return ""
	}
}

// refreshedCredentials keeps only stable identity/refresh fields from the old
// token and overlays the complete token returned by the refresh endpoint. If
// a server ever rotates a one-time refresh token, the new one wins.
func refreshedCredentials(old *Credentials, next map[string]any, now time.Time) (*Credentials, error) {
	access, _ := next["access_token"].(string)
	mac, _ := next["mac_key"].(string)
	if strings.TrimSpace(access) == "" || strings.TrimSpace(mac) == "" {
		return nil, fmt.Errorf("官方登录续期返回了无效凭据")
	}
	if old.UserID() != "" {
		if got := identityValue(next["user_id"]); got != "" && got != old.UserID() {
			return nil, fmt.Errorf("官方登录续期返回了不匹配的账号")
		}
	}
	merged := make(map[string]any, len(next)+3)
	for _, key := range []string{"refresh_token", "user_id", "account_id"} {
		if value, ok := old.Token[key]; ok {
			merged[key] = value
		}
	}
	for key, value := range next {
		merged[key] = value
	}
	if nextRefresh, _ := merged["refresh_token"].(string); strings.TrimSpace(nextRefresh) == "" {
		if old.RefreshToken() == "" {
			return nil, fmt.Errorf("官方登录续期未返回刷新凭据")
		}
		merged["refresh_token"] = old.RefreshToken()
	}
	diff := old.DiffMS
	if raw, ok := next["diff"]; ok {
		if value, ok := int64Value(raw); ok {
			diff = value
		}
	} else if raw, ok := next["server_time"].(string); ok {
		if serverTime, ok := parseServerTime(raw); ok {
			diff = serverTime.UnixMilli() - now.UnixMilli()
		}
	}
	result := &Credentials{
		Token:   merged,
		DiffMS:  diff,
		SavedAt: now.UTC().Format(time.RFC3339Nano),
	}
	if err := result.validate(); err != nil {
		return nil, fmt.Errorf("官方登录续期返回了无效凭据")
	}
	return result, nil
}

func refreshRejected(status int, code string) bool {
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return true
	}
	if status != http.StatusBadRequest {
		return false
	}
	normalized := strings.ToUpper(strings.TrimSpace(code))
	if !strings.HasPrefix(normalized, "UC/") {
		return false
	}
	return strings.Contains(normalized, "AUTH") || strings.Contains(normalized, "TOKEN") || strings.Contains(normalized, "REFRESH")
}

// RefreshCredentials exchanges a refresh token using the same endpoint and
// headers as the official Xuser SDK:
//
//	POST /v1.1/tokens/{refresh_token}/actions/refresh
//
// The refresh token is part of the URL, so this function never wraps a
// transport error whose text could contain that URL. Errors are classified
// only as ErrLoginRequired (definitive rejection) or a temporary failure.
func (c *Client) RefreshCredentials(ctx context.Context, old *Credentials) (*Credentials, error) {
	refresh := old.RefreshToken()
	if refresh == "" {
		return nil, ErrLoginRequired
	}
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.gateway()+"/v1.1/tokens/"+url.PathEscape(refresh)+"/actions/refresh", strings.NewReader("{}"))
	if err != nil {
		return nil, fmt.Errorf("无法发起官方登录续期")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("SDP-APP-ID", profileAppID)
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("Origin", "https://basic.smartedu.cn")
	req.Header.Set("Referer", "https://basic.smartedu.cn/")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("暂时无法连接官方登录服务")
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if readErr != nil {
		return nil, fmt.Errorf("暂时无法读取官方登录续期响应")
	}
	if resp.StatusCode != http.StatusOK {
		gerr := gatewayErrorFrom(resp.StatusCode, raw)
		var classified *gatewayError
		if errors.As(gerr, &classified) && refreshRejected(resp.StatusCode, classified.Code) {
			return nil, ErrLoginRequired
		}
		return nil, fmt.Errorf("官方登录续期暂时不可用（HTTP %d）", resp.StatusCode)
	}
	var next map[string]any
	if err := json.Unmarshal(raw, &next); err != nil || next == nil {
		return nil, fmt.Errorf("官方登录续期返回了无法识别的响应")
	}
	return refreshedCredentials(old, next, c.clock())
}

// DownloadAuthRejected identifies an authenticated download rejection that
// warrants checking the session. A 403 can also mean the account is not
// allowed to read that particular object, so callers must verify the session
// before treating it as an expired login.
func DownloadAuthRejected(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrUnauthorized) {
		return true
	}
	var statusErr *downloadStatusError
	return errors.As(err, &statusErr) && (statusErr.Status == http.StatusUnauthorized || statusErr.Status == http.StatusForbidden)
}
