package main

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// instanceLock keeps one running 课藏 per executable. The operating-system
// lock is released automatically if the process exits or crashes; the address
// file is separate so it can be read on every platform even while locked.
type instanceLock struct {
	file *os.File
}

func instancePaths(executable string) (lockPath, addressPath string) {
	dir, base := filepath.Dir(executable), filepath.Base(executable)
	return filepath.Join(dir, "."+base+".lock"), filepath.Join(dir, "."+base+".addr")
}

func acquireInstanceLock(executable string) (lock *instanceLock, addressPath string, alreadyRunning bool, err error) {
	lockPath, addressPath := instancePaths(executable)
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, addressPath, false, fmt.Errorf("创建单实例锁失败：%w", err)
	}
	locked, err := lockInstanceFile(file)
	if err != nil {
		_ = file.Close()
		return nil, addressPath, false, fmt.Errorf("获取单实例锁失败：%w", err)
	}
	if !locked {
		_ = file.Close()
		return nil, addressPath, true, nil
	}
	return &instanceLock{file: file}, addressPath, false, nil
}

func (l *instanceLock) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}

func writeInstanceAddress(path, rawURL string) error {
	if !validInstanceURL(rawURL) {
		return errors.New("无效的本机页面地址")
	}
	dir := filepath.Dir(path)
	file, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := file.Name()
	defer os.Remove(tmp)
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.WriteString(rawURL + "\n"); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func validInstanceURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme != "http" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}
	host := parsed.Hostname()
	if !strings.EqualFold(host, "localhost") {
		ip := net.ParseIP(strings.Trim(host, "[]"))
		if ip == nil || !ip.IsLoopback() {
			return false
		}
	}
	_, port, err := net.SplitHostPort(parsed.Host)
	return err == nil && port != ""
}

func readInstanceAddress(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	raw := strings.TrimSpace(string(data))
	if !validInstanceURL(raw) {
		return ""
	}
	return raw
}

// waitForInstanceAddress covers the small window where the first process has
// acquired the lock but has not finished binding its listener yet.
func waitForInstanceAddress(path string, timeout time.Duration) string {
	deadline := time.Now().Add(timeout)
	for {
		if address := readInstanceAddress(path); address != "" {
			return address
		}
		if !time.Now().Before(deadline) {
			return ""
		}
		time.Sleep(50 * time.Millisecond)
	}
}
