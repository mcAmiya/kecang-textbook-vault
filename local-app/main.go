// Command textbook-app opens a loopback-only browser interface for the local
// metadata catalogue. It can show the official QR login and fetch PDFs on
// demand; it never serves the token or stores a PDF in this repository. The
// catalogue is read from a signed 课迹 bundle: releases embed a verified
// snapshot for the first/offline launch, while every launch still checks for
// a newer signed revision and keeps it in an encrypted local cache.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"textbook-sync/internal/smartedu"
	"textbook-sync/local-app/internal/localapp"
)

// defaultCatalogURL is injected by the release workflow with the GitHub Pages
// address of the same owner's 课迹 repository. Source builds leave it empty
// and must pass -catalog once; later launches remember the cached source.
var defaultCatalogURL string

// version and the update endpoint are injected by the release workflow.
// Source builds show "dev" and check the official project's latest release.
var version = "dev"
var defaultUpdateURL = "https://api.github.com/repos/mcAmiya/kecang-textbook-vault/releases/latest"
var defaultUpdateRepository = "mcAmiya/kecang-textbook-vault"

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "textbook-app: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	defaultToken, err := smartedu.DefaultTokenPath()
	if err != nil {
		return err
	}
	defaultCatalogCache, err := localapp.DefaultCatalogCachePath()
	if err != nil {
		return err
	}
	catalogSource := flag.String("catalog", "", "课迹签名目录 catalog.bundle.json 的 HTTPS 地址或本地路径（省略时使用发布地址或上次缓存的来源）")
	catalogCache := flag.String("cache", defaultCatalogCache, "课迹目录的加密缓存路径")
	tokenPath := flag.String("token", defaultToken, "本机扫码凭据路径（不会通过网页返回）")
	outDir := flag.String("out", filepath.Join(home, "Downloads", "kecang"), "PDF 下载目录")
	addr := flag.String("addr", "127.0.0.1:8765", "仅限回环地址的监听地址")
	noOpen := flag.Bool("no-open", false, "只启动服务，不自动打开浏览器")
	updateDefault := os.Getenv("KECANG_UPDATE_URL")
	if updateDefault == "" {
		updateDefault = defaultUpdateURL
	}
	updateURL := flag.String("update-url", updateDefault, "GitHub Releases API 地址；设为 off 可关闭更新检查")
	updateRepository := flag.String("update-repository", defaultUpdateRepository, "发布页与下载链接所属的 GitHub 仓库（owner/repo）")
	showVersion := flag.Bool("version", false, "只输出版本号后退出（用于更新前自检）")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return nil
	}

	host, _, err := net.SplitHostPort(*addr)
	if err != nil {
		return fmt.Errorf("监听地址无效：%w", err)
	}
	if host != "localhost" {
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return errors.New("为保护本机登录态，-addr 必须是 127.0.0.1、::1 或 localhost")
		}
	}

	source := *catalogSource
	if source == "" {
		source = os.Getenv("KECANG_CATALOG_URL")
	}
	if source == "" {
		source = defaultCatalogURL
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	loaded, loadErr := localapp.LoadCatalogCached(ctx, *catalogCache, source, nil)
	cancel()
	if loadErr != nil {
		return fmt.Errorf("加载课迹目录失败：%w", loadErr)
	}
	catalog := loaded.Site
	updateDisabled := strings.EqualFold(strings.TrimSpace(*updateURL), "off")
	if updateDisabled {
		*updateURL = ""
	}
	selfPath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("无法确定当前课藏程序的位置：%w", err)
	}
	if resolved, err := filepath.EvalSymlinks(selfPath); err == nil {
		selfPath = resolved
	}
	updateReady := make(chan string, 1)
	go cleanupOldUpdateBackups(selfPath)
	app, err := localapp.New(localapp.Options{
		Catalog: catalog, TokenPath: *tokenPath, OutDir: *outDir,
		Version: version, UpdateURL: *updateURL, UpdateRepository: *updateRepository,
		DisableUpdateCheck: updateDisabled,
		UpdateReady: func(target string) {
			select {
			case updateReady <- target:
			default:
			}
		},
	})
	if err != nil {
		return err
	}

	listener, err := listenForServer(*addr, os.Getenv("KECANG_UPDATE_RESTART") == "1")
	if err != nil {
		return fmt.Errorf("无法监听 %s：%w", *addr, err)
	}
	tcpAddr, ok := listener.Addr().(*net.TCPAddr)
	if !ok || !tcpAddr.IP.IsLoopback() {
		_ = listener.Close()
		return errors.New("监听地址不是回环地址，已拒绝启动")
	}
	schemeHost := listener.Addr().String()
	pageURL := "http://" + schemeHost + "/"
	server := &http.Server{
		Handler:           app.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	fmt.Printf("课藏 · 只看签名目录，按需取回官方教材\n")
	fmt.Printf("版本：%s（确认更新后会下载、校验、替换并自动重启）\n", version)
	fmt.Printf("打开：%s\n", pageURL)
	fmt.Printf("目录：%s（%s；快照 %s，%d 本教材）\n", loaded.URL, catalogStatusText(loaded), catalog.GeneratedAt, len(catalog.Books))
	if loaded.Notice != "" {
		fmt.Printf("说明：%s\n", loaded.Notice)
	}
	fmt.Printf("目录校验：已通过课迹发布者签名；来源=%s，SHA-256=%s\n", loaded.Origin, loaded.SHA256)
	fmt.Printf("目录缓存：%s（本机加密且每次使用前验签；每次启动都会向课迹检查更新）\n", *catalogCache)
	fmt.Printf("下载：%s\n", app.OutputDir())
	fmt.Printf("凭据：%s（只保存在本机；网页不会返回其内容）\n", app.TokenPath())
	fmt.Println("按 Ctrl+C 退出。登录与下载只从本机页面发起。")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		select {
		case <-ctx.Done():
		case target := <-updateReady:
			// The response has already told the browser that a restart is in
			// progress. Stop accepting work, then hand the same address, token
			// path and download directory to the new executable.
			updateReady <- target
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()
	if !*noOpen && os.Getenv("KECANG_SUPPRESS_BROWSER") != "1" {
		go func() {
			time.Sleep(350 * time.Millisecond)
			if err := openBrowser(pageURL); err != nil {
				fmt.Fprintf(os.Stderr, "无法自动打开浏览器，请手动访问 %s（%v）\n", pageURL, err)
			}
		}()
	}
	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	select {
	case target := <-updateReady:
		if err := launchRestartedApp(selfPath); err != nil {
			return fmt.Errorf("更新 %s 已写入磁盘，但自动重启失败，请手动重新打开课藏：%w", target, err)
		}
		fmt.Printf("已更新到 %s，正在自动重启…\n", target)
	default:
	}
	return nil
}

// listenForServer normally binds exactly once. A process started by the
// in-app updater waits briefly for the previous process to release the port.
func listenForServer(address string, afterUpdate bool) (net.Listener, error) {
	deadline := time.Now().Add(20 * time.Second)
	for {
		listener, err := net.Listen("tcp", address)
		if err == nil || !afterUpdate || time.Now().After(deadline) {
			return listener, err
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func launchRestartedApp(executable string) error {
	cmd := exec.Command(executable, os.Args[1:]...)
	cmd.Env = append(os.Environ(), "KECANG_UPDATE_RESTART=1", "KECANG_SUPPRESS_BROWSER=1")
	detachProcess(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

func cleanupOldUpdateBackups(executable string) {
	backups, err := filepath.Glob(executable + ".old-*")
	if err != nil {
		return
	}
	for _, backup := range backups {
		_ = os.Remove(backup)
	}
}

func catalogStatusText(loaded *localapp.CatalogLoadResult) string {
	switch loaded.Origin {
	case "file":
		return "本地签名目录（校验签名；不检查在线更新、不写缓存）"
	case "embedded":
		if loaded.Updated {
			return "校验通过；使用发布时内置的签名目录，已写入加密缓存"
		}
		if loaded.Offline {
			return "网络不可用；使用发布时内置且通过签名校验的目录"
		}
		if loaded.Fallback {
			return "远端目录未采用；使用发布时内置且通过签名校验的目录"
		}
		return "已检查远端更新；使用发布时内置且通过签名校验的目录"
	case "cache":
		if loaded.Offline {
			return "网络不可用；使用通过签名与完整性校验的本地加密缓存"
		}
		if loaded.Fallback {
			return "远端目录未采用；使用通过签名与完整性校验的本地加密缓存"
		}
		if loaded.NotModified {
			return "已检查更新；课迹目录未变化（304），使用本地加密缓存"
		}
		return "使用通过签名与完整性校验的本地加密缓存"
	case "remote":
		if loaded.Updated {
			return "已从课迹更新；签名校验通过并写入加密缓存"
		}
		return "已检查更新；签名校验通过，目录未变化"
	default:
		return "已通过课迹发布者签名校验"
	}
}

func openBrowser(rawURL string) error {
	var name string
	var args []string
	switch runtime.GOOS {
	case "darwin":
		name = "open"
		args = []string{rawURL}
	case "windows":
		name = "rundll32"
		args = []string{"url.dll,FileProtocolHandler", rawURL}
	default:
		name = "xdg-open"
		args = []string{rawURL}
	}
	cmd := exec.Command(name, args...)
	if err := cmd.Start(); err != nil {
		return err
	}
	return nil
}
