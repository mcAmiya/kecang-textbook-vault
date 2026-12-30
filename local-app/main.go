// Command textbook-app opens a loopback-only browser interface for the local
// metadata catalogue. It can show the official QR login and fetch PDFs on
// demand; it never serves the token or stores a PDF in this repository.
package main

import (
	"context"
	"encoding/json"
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
	"textbook-sync/internal/textbook"
	"textbook-sync/local-app/internal/localapp"
)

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
	statePath := flag.String("state", filepath.Join("state", "catalog.json"), "本地元数据目录快照")
	tokenPath := flag.String("token", defaultToken, "本机扫码凭据路径（不会通过网页返回）")
	outDir := flag.String("out", filepath.Join(home, "Downloads", "textbook-sync"), "PDF 下载目录")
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

	raw, err := os.ReadFile(*statePath)
	if err != nil {
		return fmt.Errorf("读取目录快照失败：%w", err)
	}
	var state textbook.State
	if err := json.Unmarshal(raw, &state); err != nil {
		return fmt.Errorf("解析目录快照失败：%w", err)
	}
	if state.SchemaVersion != 3 {
		return fmt.Errorf("需要 schema_version 3 的目录快照，当前为 %d；请先运行 go run ./cmd/textbook-sync sync", state.SchemaVersion)
	}
	app, err := localapp.New(localapp.Options{State: state, TokenPath: *tokenPath, OutDir: *outDir})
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
	fmt.Printf("课藏 · 官方教材本地取回\n")
	fmt.Printf("打开：%s\n", pageURL)
	fmt.Printf("目录：%s（%d 本在架教材）\n", *statePath, len(state.Books))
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
