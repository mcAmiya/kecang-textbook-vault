// Package localapp serves the metadata catalogue from loopback only. It
// provides a browser UI for official QR login and on-demand PDF retrieval
// without putting a login session, a signed URL, or a PDF into the repository.
package localapp

import (
	"bytes"
	"context"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"rsc.io/qr"

	"textbook-sync/internal/smartedu"
)

const (
	maxDownloadItems = 100
	maxRequestBytes  = 1 << 20
	loginTimeout     = 180 * time.Second
)

//go:embed web/*
var webFiles embed.FS

// Options configures a local App. No option is read from the repository state
// except the already fetched metadata.
type Options struct {
	Catalog            *Site
	TokenPath          string
	OutDir             string
	Version            string
	UpdateURL          string
	UpdateRepository   string
	DisableUpdateCheck bool
	UpdateReady        func(targetVersion string)
	OpenFolder         func(path string) error
}

// VersionOption is one downloadable choice for a book. Current versions use
// key "current"; historical versions use "v:<one-based state index>".
type VersionOption struct {
	Key               string `json:"key"`
	Label             string `json:"label"`
	Kind              string `json:"kind"`
	FileName          string `json:"file_name"`
	Size              int64  `json:"upstream_size"`
	MD5               string `json:"upstream_md5,omitempty"`
	UpstreamUpdatedAt string `json:"upstream_updated_at,omitempty"`
	FirstSeenAt       string `json:"first_seen_at,omitempty"`
	Origin            string `json:"origin,omitempty"`
	Public            bool   `json:"public"`
}

// CatalogBook is the safe browser-facing projection of a stored book.
type CatalogBook struct {
	ID                string          `json:"id"`
	Active            bool            `json:"active"`
	Title             string          `json:"title"`
	Stage             string          `json:"stage"`
	Grade             string          `json:"grade"`
	Subject           string          `json:"subject"`
	Edition           string          `json:"edition"`
	Volume            string          `json:"volume"`
	Publisher         string          `json:"publisher"`
	ISBN              string          `json:"isbn"`
	CoverURL          string          `json:"cover_url"`
	ResourceType      string          `json:"resource_type"`
	FileSize          int64           `json:"upstream_size"`
	MD5               string          `json:"upstream_md5,omitempty"`
	UpstreamUpdatedAt string          `json:"upstream_updated_at,omitempty"`
	LastChangedAt     string          `json:"last_changed_at,omitempty"`
	FirstSeenAt       string          `json:"first_seen_at,omitempty"`
	Options           []VersionOption `json:"options"`
}

type catalogResponse struct {
	GeneratedAt string        `json:"generated_at"`
	Taxonomy    *Taxonomy     `json:"taxonomy,omitempty"`
	Books       []CatalogBook `json:"books"`
}

type loginSession struct {
	Status  string `json:"status"`
	QR      string `json:"qr,omitempty"`
	Message string `json:"message"`
}

type authStatus struct {
	LoggedIn       bool         `json:"logged_in"`
	Login          loginSession `json:"login"`
	User           *userProfile `json:"user,omitempty"`
	CheckFailed    bool         `json:"check_failed,omitempty"`
	ReauthRequired bool         `json:"reauth_required,omitempty"`
}

// userProfile is the complete set of account data that may cross into the
// browser. Token fields, account IDs, names, nicknames, phone numbers, email
// addresses and organisation data are intentionally absent. The official
// account endpoint does not reliably provide a nickname.
type userProfile struct {
	AvatarURL string `json:"avatar_url,omitempty"`
}

type downloadItem struct {
	BookID  string `json:"book_id"`
	Version string `json:"version"`
}

type downloadRequest struct {
	Items []downloadItem `json:"items"`
}

type downloadOutcome struct {
	BookID        string `json:"book_id"`
	Title         string `json:"title"`
	Label         string `json:"label"`
	OK            bool   `json:"ok"`
	Path          string `json:"path,omitempty"`
	Bytes         int64  `json:"bytes,omitempty"`
	SHA256        string `json:"sha256,omitempty"`
	Authenticated bool   `json:"authenticated"`
	Error         string `json:"error,omitempty"`
}

type sourceOption struct {
	VersionOption
	URL string
}

// App owns the immutable catalogue snapshot loaded at startup and the one
// in-flight login attempt. The token itself lives only in the token file.
type App struct {
	catalog   catalogResponse
	books     map[string]CatalogBook
	sources   map[string]map[string]sourceOption
	tokenPath string
	outDir    string
	qrTimeout time.Duration
	loginStop context.CancelFunc

	loadFn     func(string) (*smartedu.Credentials, error)
	saveFn     func(string, *smartedu.Credentials) error
	loginFn    func(context.Context, smartedu.LoginOptions) (*smartedu.Credentials, error)
	profileFn  func(context.Context, *smartedu.Credentials) (smartedu.Profile, error)
	refreshFn  func(context.Context, *smartedu.Credentials) (*smartedu.Credentials, error)
	downloadFn func(context.Context, string, string, string, *http.Client) (smartedu.DownloadResult, error)
	removeFn   func(string) error
	nowFn      func() time.Time
	version    string

	updateURL        string
	updateRepository string
	updateDisabled   bool
	updateClient     *http.Client
	updateTimeout    time.Duration
	updateMu         sync.Mutex
	updateState      UpdateStatus
	updateNextCheck  time.Time
	updateHasSuccess bool

	updateInstallMu      sync.Mutex
	updateInstall        updateInstallProgress
	updateInstallClient  *http.Client
	updateInstallTimeout time.Duration
	updateExecutableFn   func() (string, error)
	updatePrepareFn      func(context.Context, string, UpdateStatus, updateProgressFunc) (string, func(), error)
	updateReplaceFn      func(string, string) error
	updateReady          func(string)
	openFolderFn         func(string) error

	credentialMu   sync.Mutex
	refreshMu      sync.Mutex
	mu             sync.Mutex
	login          loginSession
	loginSequence  uint64
	reauthRequired bool
}

// New builds a local-only application. Callers should bind the returned
// handler to a loopback address; Handler itself validates POST origins too.
func New(opts Options) (*App, error) {
	if opts.Catalog == nil {
		return nil, fmt.Errorf("缺少课迹公开目录")
	}
	if opts.TokenPath == "" {
		p, err := smartedu.DefaultTokenPath()
		if err != nil {
			return nil, err
		}
		opts.TokenPath = p
	}
	if opts.OutDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		opts.OutDir = filepath.Join(home, "Downloads", "kecang")
	}
	outDir, err := filepath.Abs(opts.OutDir)
	if err != nil {
		return nil, err
	}
	version := strings.TrimSpace(opts.Version)
	if version == "" {
		version = "dev"
	}
	updateRepository := strings.TrimSpace(opts.UpdateRepository)
	if updateRepository == "" {
		updateRepository = officialUpdateRepository
	}
	if !updateRepositoryPattern.MatchString(updateRepository) {
		return nil, fmt.Errorf("更新检查仓库名无效：应为 owner/repo")
	}
	updateURL := strings.TrimSpace(opts.UpdateURL)
	if updateURL == "" {
		updateURL = officialUpdateURL
	}
	if !opts.DisableUpdateCheck {
		if err := validateUpdateEndpoint(updateURL); err != nil {
			return nil, fmt.Errorf("更新检查地址无效：%w", err)
		}
	}
	a := &App{
		tokenPath:            opts.TokenPath,
		outDir:               outDir,
		qrTimeout:            loginTimeout,
		version:              version,
		updateURL:            updateURL,
		updateRepository:     updateRepository,
		updateDisabled:       opts.DisableUpdateCheck,
		updateClient:         &http.Client{Timeout: defaultUpdateTimeout},
		updateTimeout:        defaultUpdateTimeout,
		updateState:          UpdateStatus{CurrentVersion: version, Status: "unchecked", Message: "尚未检查更新。"},
		updateInstallClient:  &http.Client{},
		updateInstallTimeout: defaultUpdateInstallTimeout,
		updateExecutableFn:   updateCurrentExecutable,
		updateReady:          opts.UpdateReady,
		openFolderFn:         opts.OpenFolder,
		books:                make(map[string]CatalogBook, len(opts.Catalog.Books)),
		sources:              make(map[string]map[string]sourceOption, len(opts.Catalog.Books)),
		loadFn:               smartedu.LoadCredentials,
		saveFn:               smartedu.SaveCredentials,
		loginFn: func(ctx context.Context, lo smartedu.LoginOptions) (*smartedu.Credentials, error) {
			return smartedu.NewClient().Login(ctx, lo)
		},
		profileFn: func(ctx context.Context, creds *smartedu.Credentials) (smartedu.Profile, error) {
			client := smartedu.NewClient()
			client.HTTP.Timeout = 15 * time.Second
			return client.Profile(ctx, creds)
		},
		refreshFn: func(ctx context.Context, creds *smartedu.Credentials) (*smartedu.Credentials, error) {
			client := smartedu.NewClient()
			client.HTTP.Timeout = 20 * time.Second
			return client.RefreshCredentials(ctx, creds)
		},
		downloadFn: smartedu.Download,
		removeFn:   os.Remove,
		nowFn:      time.Now,
		login:      loginSession{Status: "idle", Message: "尚未开始登录"},
	}
	a.updatePrepareFn = a.prepareUpdate
	a.updateReplaceFn = replaceUpdateExecutable
	if a.openFolderFn == nil {
		a.openFolderFn = openFolder
	}
	a.catalog = catalogResponse{GeneratedAt: opts.Catalog.GeneratedAt, Taxonomy: opts.Catalog.Taxonomy}
	a.catalog.Books = make([]CatalogBook, 0, len(opts.Catalog.Books))
	for _, book := range opts.Catalog.Books {
		view, sources := projectBook(book)
		a.catalog.Books = append(a.catalog.Books, view)
		a.books[book.ID] = view
		a.sources[book.ID] = sources
	}
	return a, nil
}

// projectBook deliberately drops the raw tag array and all internal fields
// that the browser does not need.
func projectBook(book SourceBook) (CatalogBook, map[string]sourceOption) {
	m := book.Metadata
	title := m.Title
	if strings.TrimSpace(title) == "" {
		title = "未命名教材"
	}
	view := CatalogBook{
		ID: book.ID, Active: book.Active, Title: title, Stage: m.Stage, Grade: m.Grade,
		Subject: m.Subject, Edition: m.Edition, Volume: m.Volume, Publisher: m.Publisher,
		ISBN: m.ISBN, CoverURL: m.CoverURL, ResourceType: m.ResourceType,
		FileSize: m.FileSize, MD5: m.MD5, UpstreamUpdatedAt: m.UpstreamUpdatedAt,
		LastChangedAt: book.LastChangedAt, FirstSeenAt: book.FirstSeenAt,
		Options: make([]VersionOption, 0, len(book.Versions)+1),
	}
	sources := make(map[string]sourceOption, len(book.Versions)+1)
	add := func(opt VersionOption, rawURL string) {
		view.Options = append(view.Options, opt)
		sources[opt.Key] = sourceOption{VersionOption: opt, URL: rawURL}
	}
	currentURL := strings.TrimSpace(m.OfficialPDFURL)
	if currentURL != "" {
		name := m.OriginalPDFName
		if strings.TrimSpace(name) == "" {
			name = displayFileName(currentURL)
		}
		opt := VersionOption{
			Key: "current", Label: "当前版本", Kind: "current", FileName: name,
			Size: m.FileSize, MD5: m.MD5, UpstreamUpdatedAt: m.UpstreamUpdatedAt,
			FirstSeenAt: book.FirstSeenAt, Public: book.Active,
		}
		add(opt, currentURL)
	}
	for i, v := range book.Versions {
		if currentURL != "" && sameIdentity(m, v) {
			continue
		}
		rawURL := strings.TrimSpace(v.SourceURL)
		if rawURL == "" {
			continue
		}
		n := i + 1
		opt := VersionOption{
			Key: "v:" + strconv.Itoa(n), Label: fmt.Sprintf("历史版本 %d", n),
			Kind: "history", FileName: displayFileName(rawURL), Size: v.FileSize,
			MD5: v.MD5, UpstreamUpdatedAt: v.UpstreamUpdatedAt,
			FirstSeenAt: v.FirstSeenAt, Origin: v.Origin, Public: false,
		}
		add(opt, rawURL)
	}
	return view, sources
}

func sameIdentity(m SourceMetadata, v SourceVersion) bool {
	if v.SourceURL != m.OfficialPDFURL {
		return false
	}
	return v.MD5 == "" || m.MD5 == "" || strings.EqualFold(v.MD5, m.MD5)
}

func displayFileName(raw string) string {
	name := path.Base(raw)
	if decoded, err := url.PathUnescape(name); err == nil && decoded != "" {
		name = decoded
	}
	if strings.TrimSpace(name) == "" || name == "." || name == "/" {
		return "document.pdf"
	}
	return name
}

func (a *App) setLogin(fn func(*loginSession)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	fn(&a.login)
}

func (a *App) currentLogin() loginSession {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.login
}

// loginStatusWriter translates the SDK's human-readable scan progress into
// the small state machine polled by the browser.
type loginStatusWriter struct{ app *App }

func (w loginStatusWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "已扫码") {
		w.app.setLogin(func(s *loginSession) {
			s.Status = "scanned"
			s.Message = "已扫码，请在官方 App 中确认登录"
		})
	}
	return len(p), nil
}

func (a *App) runLogin(ctx context.Context, sequence uint64) {
	creds, err := a.loginFn(ctx, smartedu.LoginOptions{
		StatusWriter: loginStatusWriter{app: a},
		RenderQR: func(raw string) error {
			code, err := qr.Encode(raw, qr.M)
			if err != nil {
				return err
			}
			image := "data:image/png;base64," + base64.StdEncoding.EncodeToString(code.PNG())
			a.setLogin(func(s *loginSession) {
				s.Status = "waiting"
				s.QR = image
				s.Message = "请用官方「智慧中小学」App 扫码并确认"
			})
			return nil
		},
	})
	a.mu.Lock()
	if a.loginSequence != sequence || ctx.Err() != nil {
		a.mu.Unlock()
		return
	}
	a.mu.Unlock()
	if err != nil {
		status := "error"
		message := "登录失败：" + err.Error()
		if errors.Is(err, smartedu.ErrQRExpired) || errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			status = "expired"
			message = "二维码已过期，请重新获取"
		}
		a.setLogin(func(s *loginSession) { s.Status = status; s.QR = ""; s.Message = message })
		return
	}
	// Keep the generation check and the token write under the same lock as
	// logout. A login that finishes after logout must not recreate the file.
	a.mu.Lock()
	if a.loginSequence != sequence || ctx.Err() != nil {
		a.mu.Unlock()
		return
	}
	if err := a.writeCredentials(creds); err != nil {
		a.mu.Unlock()
		a.setLogin(func(s *loginSession) {
			s.Status = "error"
			s.QR = ""
			s.Message = "登录已确认，但保存本机凭据失败：" + err.Error()
		})
		return
	}
	a.login.Status = "success"
	a.login.QR = ""
	a.login.Message = "已登录。凭据只保存在这台电脑。"
	a.reauthRequired = false
	a.mu.Unlock()
}

func (a *App) handleLoginStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	a.mu.Lock()
	switch a.login.Status {
	case "starting", "waiting", "scanned":
		session := a.login
		a.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"error": "登录二维码正在等待确认，请先完成或等待其过期", "login": session})
		return
	}
	if a.loginStop != nil {
		a.loginStop()
	}
	a.loginSequence++
	sequence := a.loginSequence
	ctx, cancel := context.WithTimeout(context.Background(), a.qrTimeout)
	a.loginStop = cancel
	a.login = loginSession{Status: "starting", Message: "正在获取官方登录二维码…"}
	a.mu.Unlock()

	go func() {
		defer cancel()
		a.runLogin(ctx, sequence)
	}()
	writeJSON(w, http.StatusOK, a.currentLogin())
}

func (a *App) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	outcome := a.verifySession(r.Context())
	status := authStatus{
		LoggedIn: outcome.loggedIn, CheckFailed: outcome.checkFailed,
		ReauthRequired: a.currentReauthRequired(),
	}
	if outcome.loggedIn {
		status.User = &userProfile{AvatarURL: outcome.profile.AvatarURL}
	}
	status.Login = a.currentLogin()
	writeJSON(w, http.StatusOK, status)
}

func (a *App) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	a.mu.Lock()
	a.loginSequence++
	if a.loginStop != nil {
		a.loginStop()
		a.loginStop = nil
	}
	a.login = loginSession{Status: "idle", Message: "已退出登录，请重新扫码"}
	a.reauthRequired = false
	err := a.removeCredentials()
	a.mu.Unlock()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "退出失败：无法删除本机登录凭据"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "logged_in": false})
}

func (a *App) handleCatalog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	writeJSON(w, http.StatusOK, a.catalog)
}

func (a *App) resolve(item downloadItem) (CatalogBook, sourceOption, bool) {
	book, ok := a.books[item.BookID]
	if !ok {
		return CatalogBook{}, sourceOption{}, false
	}
	opt, ok := a.sources[item.BookID][item.Version]
	return book, opt, ok
}

func safeFilePart(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsControl(r) || strings.ContainsRune(`/\:*?"<>|`, r) {
			b.WriteRune('_')
		} else {
			b.WriteRune(r)
		}
	}
	out := strings.Trim(strings.TrimSpace(b.String()), ".")
	if out == "" {
		return "textbook"
	}
	runes := []rune(out)
	if len(runes) > 64 {
		out = string(runes[:64])
	}
	return out
}

// freshOutputPath never overwrites a previously downloaded PDF. Historical
// version numbers match the labels shown in the browser.
func (a *App) freshOutputPath(book CatalogBook, opt sourceOption) (string, error) {
	id := strings.ReplaceAll(book.ID, "-", "")
	if len(id) > 8 {
		id = id[:8]
	}
	suffix := "当前版本"
	if strings.HasPrefix(opt.Key, "v:") {
		n, _ := strconv.Atoi(strings.TrimPrefix(opt.Key, "v:"))
		suffix = fmt.Sprintf("历史版本%d", n)
	}
	base := safeFilePart(book.Title) + "_" + id + "_" + suffix
	for i := 1; i < 10000; i++ {
		name := base + ".pdf"
		if i > 1 {
			name = base + "_" + strconv.Itoa(i) + ".pdf"
		}
		candidate := filepath.Join(a.outDir, name)
		_, err := os.Lstat(candidate)
		if errors.Is(err, os.ErrNotExist) {
			return candidate, nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", errors.New("无法为下载文件生成不重复的名称")
}

func (a *App) handleDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var request downloadRequest
	if err := dec.Decode(&request); err != nil {
		badRequest(w, "请求格式无效："+err.Error())
		return
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		badRequest(w, "请求只能包含一个 JSON 对象")
		return
	}
	if len(request.Items) == 0 {
		badRequest(w, "请先选择至少一个版本")
		return
	}
	if len(request.Items) > maxDownloadItems {
		badRequest(w, fmt.Sprintf("一次最多下载 %d 个文件，请分批取回", maxDownloadItems))
		return
	}
	needsLogin := false
	for _, item := range request.Items {
		if _, opt, ok := a.resolve(item); ok && !opt.Public {
			needsLogin = true
			break
		}
	}
	// Authentication is checked before creating the output directory or
	// invoking any download. Thus a request that mixes public and protected
	// versions is blocked atomically while signed out: no partial batch, no
	// empty folder left behind.
	if needsLogin {
		outcome := a.verifySession(r.Context())
		if outcome.reauth {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"code": "login_expired", "reauth_required": true,
				"error": "官方登录已过期或已失效，请重新扫码登录后再取回",
			})
			return
		}
		if outcome.checkFailed {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"code": "auth_check_failed", "error": "暂时无法验证官方登录状态，本次没有下载任何文件，请稍后重试",
			})
			return
		}
		if !outcome.loggedIn {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"code": "login_required", "error": "所选版本需要登录官方账号，请扫码登录；登录成功后会自动继续下载",
			})
			return
		}
	}
	if err := os.MkdirAll(a.outDir, 0o755); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "无法创建下载目录：" + err.Error()})
		return
	}
	outcomes := make([]downloadOutcome, 0, len(request.Items))
	reauthRequired := false
	authError := ""
	for _, item := range request.Items {
		if reauthRequired {
			break
		}
		book, opt, ok := a.resolve(item)
		if !ok {
			outcomes = append(outcomes, downloadOutcome{
				BookID: item.BookID, Title: book.Title, Label: item.Version,
				Error: "目录中没有这个版本，请刷新页面后重试",
			})
			continue
		}
		out := downloadOutcome{BookID: book.ID, Title: book.Title, Label: opt.Label}
		outPath, err := a.freshOutputPath(book, opt)
		if err != nil {
			out.Error = "无法准备下载路径：" + err.Error()
			outcomes = append(outcomes, out)
			continue
		}
		if !opt.Public {
			// Re-check the local session before every protected item. This does
			// not hit the network unless the token is due for refresh; it lets a
			// long batch switch to the freshly persisted token mid-way.
			creds, _, sessionErr := a.sessionCredentials(r.Context())
			if sessionErr != nil {
				_ = os.Remove(outPath)
				if errors.Is(sessionErr, smartedu.ErrLoginRequired) {
					reauthRequired = true
					authError = "官方登录已过期或已失效，请重新扫码登录后再取回剩余版本"
				} else {
					out.Error = "暂时无法验证官方登录状态，请稍后重试"
					outcomes = append(outcomes, out)
				}
				continue
			}
			if creds == nil {
				_ = os.Remove(outPath)
				reauthRequired = true
				authError = "已退出登录，请重新扫码登录后再取回剩余版本"
				continue
			}
		}
		result, err := a.downloadFn(r.Context(), opt.URL, outPath, a.tokenPath, nil)
		if err != nil && !opt.Public && smartedu.DownloadAuthRejected(err) {
			check := a.verifySession(r.Context())
			if check.reauth {
				reauthRequired = true
				authError = "官方登录已过期或已失效，请重新扫码登录后再取回剩余版本"
				_ = os.Remove(outPath)
				continue
			}
			if check.checkFailed {
				out.Error = "暂时无法验证官方登录状态，请稍后重试"
				_ = os.Remove(outPath)
				outcomes = append(outcomes, out)
				continue
			}
			if check.loggedIn {
				creds, _, sessionErr := a.sessionCredentials(r.Context())
				if sessionErr != nil || creds == nil {
					_ = os.Remove(outPath)
					if errors.Is(sessionErr, smartedu.ErrLoginRequired) {
						reauthRequired = true
						authError = "官方登录已过期或已失效，请重新扫码登录后再取回剩余版本"
					} else {
						out.Error = "暂时无法验证官方登录状态，请稍后重试"
						outcomes = append(outcomes, out)
					}
					continue
				}
				// The session is valid (possibly after refresh): retry this one
				// item once with the updated credential.
				result, err = a.downloadFn(r.Context(), opt.URL, outPath, a.tokenPath, nil)
			} else {
				_ = os.Remove(outPath)
				reauthRequired = true
				authError = "已退出登录，请重新扫码登录后再取回剩余版本"
				continue
			}
		}
		if err != nil {
			out.Error = err.Error()
			// A failed request must not leave a truncated file looking usable.
			_ = os.Remove(outPath)
			outcomes = append(outcomes, out)
			continue
		}
		if result.Path == "" {
			result.Path = outPath
		}
		out.OK = true
		out.Path = result.Path
		out.Bytes = result.Bytes
		out.SHA256 = result.SHA256
		out.Authenticated = result.Authenticated
		outcomes = append(outcomes, out)
	}
	payload := map[string]any{"out_dir": a.outDir, "results": outcomes}
	if reauthRequired {
		payload["reauth_required"] = true
		payload["auth_error"] = authError
	}
	writeJSON(w, http.StatusOK, payload)
}

func (a *App) handleStatic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	names := map[string]string{
		"/": "index.html", "/index.html": "index.html", "/app.js": "app.js",
		"/style.css": "style.css", "/favicon.svg": "favicon.svg",
	}
	name, ok := names[r.URL.Path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	data, err := webFiles.ReadFile("web/" + name)
	if err != nil {
		http.Error(w, "界面资源缺失", http.StatusInternalServerError)
		return
	}
	contentType := map[string]string{
		"index.html": "text/html; charset=utf-8", "app.js": "text/javascript; charset=utf-8",
		"style.css": "text/css; charset=utf-8", "favicon.svg": "image/svg+xml",
	}[name]
	w.Header().Set("Content-Type", contentType)
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
}

func (a *App) secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data: https:; style-src 'self'; script-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		// Checking the Host as well as the listener address prevents a DNS
		// rebinding page from turning its own origin into this loopback API.
		if !loopbackHost(r.Host) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "只接受本机回环地址访问"})
			return
		}
		if r.Method == http.MethodPost {
			// A browser cannot forge Origin. Rejecting another origin, and
			// requiring JSON, prevents form-based cross-site requests.
			if origin := r.Header.Get("Origin"); origin != "" {
				u, err := url.Parse(origin)
				if err != nil || u.Scheme != "http" || u.Host != r.Host || u.User != nil {
					writeJSON(w, http.StatusForbidden, map[string]any{"error": "只接受来自本机页面的操作"})
					return
				}
			}
			kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil || kind != "application/json" {
				writeJSON(w, http.StatusUnsupportedMediaType, map[string]any{"error": "请求必须使用 application/json"})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func loopbackHost(hostport string) bool {
	host := hostport
	if parsed, _, err := net.SplitHostPort(hostport); err == nil {
		host = parsed
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// Handler returns all API and embedded UI routes.
func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/catalog", a.handleCatalog)
	mux.HandleFunc("/api/auth/status", a.handleAuthStatus)
	mux.HandleFunc("/api/login", a.handleLoginStart)
	mux.HandleFunc("/api/logout", a.handleLogout)
	mux.HandleFunc("/api/download", a.handleDownload)
	mux.HandleFunc("/api/open-folder", a.handleOpenFolder)
	mux.HandleFunc("/api/update/status", a.handleUpdateStatus)
	mux.HandleFunc("/api/update/check", a.handleUpdateCheck)
	mux.HandleFunc("/api/update/install", a.handleUpdateInstall)
	mux.HandleFunc("/", a.handleStatic)
	return a.secure(mux)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func methodNotAllowed(w http.ResponseWriter, allowed string) {
	w.Header().Set("Allow", allowed)
	writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "不支持这个请求方法"})
}

func badRequest(w http.ResponseWriter, message string) {
	writeJSON(w, http.StatusBadRequest, map[string]any{"error": message})
}

func (a *App) handleOpenFolder(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	info, err := os.Stat(a.outDir)
	if err != nil {
		status := http.StatusInternalServerError
		message := "无法确认下载文件夹：" + err.Error()
		if os.IsNotExist(err) {
			status = http.StatusNotFound
			message = "下载文件夹尚不存在，请先取回教材后再打开。"
		}
		writeJSON(w, status, map[string]any{"error": message, "path": a.outDir})
		return
	}
	if !info.IsDir() {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "下载目录被同名文件占用，请检查：" + a.outDir, "path": a.outDir})
		return
	}
	if err := a.openFolderFn(a.outDir); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error": "无法自动打开下载文件夹，请手动打开：" + a.outDir, "path": a.outDir,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"opened": true, "path": a.outDir})
}

// OutputDir is exported for the command's startup status line and for tests.
func (a *App) OutputDir() string { return a.outDir }

// TokenPath is a local filesystem path, never a credential.
func (a *App) TokenPath() string { return a.tokenPath }
