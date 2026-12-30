// Command textbook-app opens a loopback-only browser interface for the local
// metadata catalogue. It can show the official QR login and fetch PDFs on
// demand; it never serves the token or stores a PDF in this repository.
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
// address of the companion 课迹 repository. The catalogue is always fetched
// and verified at startup; no snapshot is compiled into this binary.
var defaultCatalogURL string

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
	catalogSource := flag.String("catalog", "", "课迹公开目录 catalog.json 的 URL 或路径（省略时使用发布地址或上次缓存的来源）")
	catalogCache := flag.String("cache", defaultCatalogCache, "课迹目录的加密缓存路径")
	tokenPath := flag.String("token", defaultToken, "本机扫码凭据路径（不会通过网页返回）")
	outDir := flag.String("out", filepath.Join(home, "Downloads", "kecang"), "PDF 下载目录")
	addr := flag.String("addr", "127.0.0.1:8765", "仅限回环地址的监听地址")
	noOpen := flag.Bool("no-open", false, "只启动服务，不自动打开浏览器")
	flag.Parse()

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
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	loaded, loadErr := localapp.LoadCatalogCached(ctx, *catalogCache, source, nil)
	cancel()
	if loadErr != nil {
		return fmt.Errorf("加载课迹目录失败：%w", loadErr)
	}
	catalog := loaded.Site
	app, err := localapp.New(localapp.Options{Catalog: catalog, TokenPath: *tokenPath, OutDir: *outDir})
	if err != nil {
		return err
	}

	listener, err := net.Listen("tcp", *addr)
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
	fmt.Printf("课藏 · 从课迹目录按需取回官方教材\n")
	fmt.Printf("打开：%s\n", pageURL)
	catalogStatus := "已从课迹更新并加密保存"
	if !strings.HasPrefix(loaded.URL, "http://") && !strings.HasPrefix(loaded.URL, "https://") {
		catalogStatus = "本地文件（不检查在线更新、不写入缓存）"
	} else if loaded.Offline {
		catalogStatus = "网络不可用，使用通过完整性校验的本地加密缓存"
	} else if loaded.NotModified {
		catalogStatus = "已检查更新，课迹目录未变化"
	} else if !loaded.Updated {
		catalogStatus = "已检查更新，目录内容未变化"
	}
	fmt.Printf("目录：%s（%s；快照 %s，%d 本教材）\n", loaded.URL, catalogStatus, catalog.GeneratedAt, len(catalog.Books))
	fmt.Printf("目录缓存：%s（仅本机可读；每次启动都会向课迹检查更新）\n", *catalogCache)
	fmt.Printf("下载：%s\n", app.OutputDir())
	fmt.Printf("凭据：%s（只保存在本机；网页不会返回其内容）\n", app.TokenPath())
	fmt.Println("按 Ctrl+C 退出。登录与下载只从本机页面发起。")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()
	if !*noOpen {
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
	return nil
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
