package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestInstanceLockRejectsSecondOwnerAndStoresLoopbackAddress(t *testing.T) {
	executable := filepath.Join(t.TempDir(), "kecang")
	first, addressPath, alreadyRunning, err := acquireInstanceLock(executable)
	if err != nil {
		t.Fatalf("first lock: %v", err)
	}
	if alreadyRunning || first == nil {
		t.Fatalf("first lock unexpectedly reported an existing owner")
	}
	defer first.Close()

	second, _, alreadyRunning, err := acquireInstanceLock(executable)
	if err != nil {
		t.Fatalf("second lock probe: %v", err)
	}
	if second != nil || !alreadyRunning {
		if second != nil {
			_ = second.Close()
		}
		t.Fatalf("second lock was not rejected while the first was held")
	}

	address := "http://127.0.0.1:19051/"
	if err := writeInstanceAddress(addressPath, address); err != nil {
		t.Fatalf("write address: %v", err)
	}
	if got := waitForInstanceAddress(addressPath, time.Second); got != address {
		t.Fatalf("instance address = %q, want %q", got, address)
	}
	data, err := os.ReadFile(addressPath)
	if err != nil {
		t.Fatalf("read address: %v", err)
	}
	if !strings.HasPrefix(string(data), address+"\n") {
		t.Fatalf("unexpected address file %q", data)
	}

	if err := first.Close(); err != nil {
		t.Fatalf("close lock: %v", err)
	}
	third, _, alreadyRunning, err := acquireInstanceLock(executable)
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	if third == nil || alreadyRunning {
		t.Fatalf("lock was not reusable after the owner closed it")
	}
	_ = third.Close()
}

func TestInstanceAddressRejectsNonLoopbackAndCredentials(t *testing.T) {
	for _, invalid := range []string{
		"https://127.0.0.1:8765/",
		"http://example.com:8765/",
		"http://user:pass@127.0.0.1:8765/",
		"http://127.0.0.1:8765/?token=secret",
		"http://127.0.0.1/",
		"http://127.0.0.1:8765/#fragment",
	} {
		if validInstanceURL(invalid) {
			t.Errorf("validInstanceURL(%q) = true", invalid)
		}
	}
	addressPath := filepath.Join(t.TempDir(), "address")
	if err := os.WriteFile(addressPath, []byte("http://example.com:8765/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readInstanceAddress(addressPath); got != "" {
		t.Fatalf("unsafe address was accepted: %q", got)
	}
	for _, valid := range []string{
		"http://127.0.0.1:8765/",
		"http://localhost:19051/",
		"http://[::1]:8765/",
	} {
		if !validInstanceURL(valid) {
			t.Errorf("validInstanceURL(%q) = false", valid)
		}
	}
}
