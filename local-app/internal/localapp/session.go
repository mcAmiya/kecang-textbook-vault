package localapp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"textbook-sync/internal/smartedu"
)

const (
	// Refresh slightly before the official expiry so an in-flight download does
	// not start with a token that is about to become unusable.
	refreshLeeway = 2 * time.Minute
	// Token rotation should finish even if the browser tab is closed while the
	// request is in flight; otherwise a consumed one-time refresh token could be
	// lost before it is persisted.
	refreshTimeout = 20 * time.Second
)

func (a *App) now() time.Time {
	if a.nowFn != nil {
		return a.nowFn()
	}
	return time.Now()
}

func (a *App) readCredentials() (*smartedu.Credentials, error) {
	a.credentialMu.Lock()
	defer a.credentialMu.Unlock()
	creds, err := a.loadFn(a.tokenPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return creds, err
}

// writeCredentials is called while the login mutex is held by runLogin. Lock
// order is always login.mu -> credentialMu; credential-only readers never take
// login.mu, so no reverse lock order exists.
func (a *App) writeCredentials(creds *smartedu.Credentials) error {
	a.credentialMu.Lock()
	defer a.credentialMu.Unlock()
	return a.saveFn(a.tokenPath, creds)
}

func (a *App) removeCredentials() error {
	a.credentialMu.Lock()
	defer a.credentialMu.Unlock()
	err := a.removeFn(a.tokenPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// replaceCredentialsIfCurrent commits a refresh only if the same access token
// is still on disk. A logout or a newer QR login always wins.
func (a *App) replaceCredentialsIfCurrent(source, next *smartedu.Credentials) (*smartedu.Credentials, bool, error) {
	a.credentialMu.Lock()
	defer a.credentialMu.Unlock()
	current, err := a.loadFn(a.tokenPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if current == nil {
		return nil, false, nil
	}
	if current.AccessToken() != source.AccessToken() {
		return current, false, nil
	}
	if err := a.saveFn(a.tokenPath, next); err != nil {
		return nil, false, err
	}
	return next, true, nil
}

// markReauth permanently retires the rejected credential. It deliberately
// keeps an in-progress QR login untouched, so a late refresh failure cannot
// erase the state of a new login the user has already started.
func (a *App) markReauth(source *smartedu.Credentials) {
	if source == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.credentialMu.Lock()
	current, err := a.loadFn(a.tokenPath)
	sameSession := err == nil && current != nil && current.AccessToken() == source.AccessToken()
	if sameSession {
		_ = a.removeFn(a.tokenPath)
	}
	a.credentialMu.Unlock()
	// A request started before logout or a newer QR login can fail after that
	// newer state was installed. Its rejection belongs to the retired session
	// and must neither delete the new credentials nor raise a fresh re-login
	// prompt. Only the still-current session (or one already marked by a
	// concurrent request) may switch the app to reauthentication.
	if !sameSession && !a.reauthRequired {
		return
	}
	a.reauthRequired = true
	switch a.login.Status {
	case "starting", "waiting", "scanned":
		// Keep the QR code and scan progress visible.
	default:
		a.login = loginSession{Status: "expired", Message: "官方登录已过期或已失效，请重新扫码登录官方账号"}
	}
}

func (a *App) currentReauthRequired() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.reauthRequired
}

// refreshSession is a single-flight refresh. Waiting callers reload the token
// file after the first refresh commits and simply reuse the new credential.
func (a *App) refreshSession(ctx context.Context, source *smartedu.Credentials) (*smartedu.Credentials, bool, error) {
	a.refreshMu.Lock()
	defer a.refreshMu.Unlock()
	current, err := a.readCredentials()
	if err != nil {
		return nil, false, fmt.Errorf("无法读取本机官方登录凭据")
	}
	if current == nil {
		return nil, false, nil
	}
	if current.AccessToken() != source.AccessToken() {
		return current, true, nil
	}
	if current.RefreshToken() == "" {
		a.markReauth(current)
		return nil, false, smartedu.ErrLoginRequired
	}
	refreshCtx, cancel := context.WithTimeout(context.Background(), refreshTimeout)
	defer cancel()
	if ctx != nil {
		// Keep cancellation observable to tests while intentionally letting the
		// network call use its own short deadline for token-rotation safety.
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
	}
	next, err := a.refreshFn(refreshCtx, current)
	if err != nil {
		if errors.Is(err, smartedu.ErrLoginRequired) {
			a.markReauth(current)
			return nil, false, smartedu.ErrLoginRequired
		}
		return nil, false, err
	}
	if next == nil {
		return nil, false, fmt.Errorf("官方登录续期返回了无效凭据")
	}
	saved, committed, err := a.replaceCredentialsIfCurrent(current, next)
	if err != nil {
		return nil, false, fmt.Errorf("无法保存续期后的本机凭据")
	}
	if committed {
		return saved, true, nil
	}
	if saved == nil {
		// Logout happened while the refresh request was in flight.
		return nil, false, nil
	}
	// A newer credential was installed concurrently; use it rather than the
	// response of the superseded refresh.
	return saved, true, nil
}

// sessionCredentials returns usable credentials and whether they changed
// during this call. Unknown expiry remains usable until the server rejects it.
func (a *App) sessionCredentials(ctx context.Context) (*smartedu.Credentials, bool, error) {
	creds, err := a.readCredentials()
	if err != nil {
		return nil, false, fmt.Errorf("无法读取本机官方登录凭据")
	}
	if creds == nil {
		return nil, false, nil
	}
	expiring, known := creds.ExpiresWithin(a.now(), refreshLeeway)
	if known && expiring {
		if creds.RefreshToken() == "" {
			a.markReauth(creds)
			return nil, false, smartedu.ErrLoginRequired
		}
		return a.refreshSession(ctx, creds)
	}
	return creds, false, nil
}

type sessionOutcome struct {
	creds       *smartedu.Credentials
	profile     smartedu.Profile
	loggedIn    bool
	checkFailed bool
	reauth      bool
}

// verifySession uses the official profile endpoint as the authority. A 401
// or 403 gets one refresh attempt, regardless of whether the local expiry was
// known; if the newly refreshed token is rejected too, the user must scan again.
func (a *App) verifySession(ctx context.Context) sessionOutcome {
	creds, refreshed, err := a.sessionCredentials(ctx)
	if err != nil {
		return sessionOutcome{reauth: errors.Is(err, smartedu.ErrLoginRequired), checkFailed: !errors.Is(err, smartedu.ErrLoginRequired)}
	}
	if creds == nil {
		return sessionOutcome{}
	}
	for attempt := 0; attempt < 2; attempt++ {
		profile, err := a.profileFn(ctx, creds)
		if err == nil {
			return sessionOutcome{creds: creds, profile: profile, loggedIn: true}
		}
		if !errors.Is(err, smartedu.ErrUnauthorized) {
			return sessionOutcome{checkFailed: true}
		}
		if refreshed {
			a.markReauth(creds)
			return sessionOutcome{reauth: true}
		}
		next, changed, rerr := a.refreshSession(ctx, creds)
		if rerr != nil {
			if errors.Is(rerr, smartedu.ErrLoginRequired) {
				return sessionOutcome{reauth: true}
			}
			return sessionOutcome{checkFailed: true}
		}
		if next == nil {
			return sessionOutcome{}
		}
		creds, refreshed = next, changed
		// The loop retries profile exactly once with the refreshed credential.
	}
	a.markReauth(creds)
	return sessionOutcome{reauth: true}
}
