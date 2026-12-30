// Command textbook-app opens a loopback-only browser interface for the local
// metadata catalogue. It can show the official QR login and fetch PDFs on
// demand; it never serves the token or stores a PDF in this repository.
package main

import (
	"context"
	_ "embed"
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
	"syscall"
	"time"

	"textbook-sync/internal/smartedu"
	"textbook-sync/local-app/internal/localapp"
)

// defaultCatalogURL is injected by the release workflow with the GitHub Pages
// address of the companion 课迹 repository. A snapshot is embedded as an
// offline fallback so the app still opens without network access.
var defaultCatalogURL string

//go:embed catalog.snapshot.json
var bundledCatalog []byte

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
	catalogSource := flag.String("catalog", "", "课迹公开目录 catalog.json 的 URL 或路径（省略时使用发布地址或内置快照）")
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
	explicit := source != ""
	if source == "" {
		source = os.Getenv("KECANG_CATALOG_URL")
		explicit = source != ""
	}
	if source == "" {
		source = defaultCatalogURL
	}
	var catalog *localapp.Site
	catalogLabel := "内置课迹快照"
	if source != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		loaded, loadErr := localapp.LoadCatalog(ctx, source, nil)
		cancel()
		if loadErr == nil {
			catalog = loaded
			catalogLabel = source
		} else if explicit {
			return fmt.Errorf("加载课迹目录失败：%w", loadErr)
		} else {
			fmt.Fprintf(os.Stderr, "无法更新在线课迹目录（%v），改用内置快照。\n", loadErr)
		}
	}
	if catalog == nil {
		var parseErr error
		catalog, parseErr = localapp.ParseCatalog(bundledCatalog)
		if parseErr != nil {
			return fmt.Errorf("内置课迹快照损坏：%w", parseErr)
		}
		if source == "" {
			catalogLabel = "内置课迹快照"
		}
	}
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
	fmt.Printf("目录：%s（快照 %s，%d 本教材）\n", catalogLabel, catalog.GeneratedAt, len(catalog.Books))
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
