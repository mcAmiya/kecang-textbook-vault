package main

import (
	"fmt"
	"net"
	"strconv"
	"testing"
	"time"
)

func occupyTestPort(t *testing.T) (net.Listener, int) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("occupy test port: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener, listener.Addr().(*net.TCPAddr).Port
}

func TestListenForServerFallsBackWhenPreferredPortIsOccupied(t *testing.T) {
	occupied, port := occupyTestPort(t)
	address := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))

	listener, changed, err := listenForServer(address, false)
	if err != nil {
		t.Fatalf("listen with occupied preferred port: %v", err)
	}
	defer listener.Close()
	if !changed {
		t.Fatal("port fallback was not reported")
	}
	if got := listener.Addr().(*net.TCPAddr).Port; got == port {
		t.Fatalf("fallback kept occupied port %d", port)
	}
	if !occupied.Addr().(*net.TCPAddr).IP.IsLoopback() {
		t.Fatal("test listener unexpectedly left loopback")
	}
}

func TestListenForServerAcceptsExplicitEphemeralPort(t *testing.T) {
	listener, changed, err := listenForServer("127.0.0.1:0", false)
	if err != nil {
		t.Fatalf("listen on port zero: %v", err)
	}
	defer listener.Close()
	if changed {
		t.Fatal("explicit port zero should not be reported as fallback")
	}
	if listener.Addr().(*net.TCPAddr).Port == 0 {
		t.Fatal("OS did not assign a concrete port")
	}
}

func TestListenForServerUpdateRestartWaitsForSamePort(t *testing.T) {
	previousWait, previousInterval := updatePortReleaseWait, updatePortRetryInterval
	updatePortReleaseWait, updatePortRetryInterval = 2*time.Second, 10*time.Millisecond
	defer func() {
		updatePortReleaseWait, updatePortRetryInterval = previousWait, previousInterval
	}()

	occupied, port := occupyTestPort(t)
	address := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	go func() {
		time.Sleep(120 * time.Millisecond)
		_ = occupied.Close()
	}()

	listener, changed, err := listenForServer(address, true)
	if err != nil {
		t.Fatalf("wait for update restart port: %v", err)
	}
	defer listener.Close()
	if changed {
		t.Fatal("update restart fell back instead of reusing released port")
	}
	if got := listener.Addr().(*net.TCPAddr).Port; got != port {
		t.Fatalf("update restart bound port %d, want %d", got, port)
	}
}

func TestListenForServerUpdateRestartFallsBackAfterDeadline(t *testing.T) {
	previousWait, previousInterval := updatePortReleaseWait, updatePortRetryInterval
	updatePortReleaseWait, updatePortRetryInterval = 80*time.Millisecond, 10*time.Millisecond
	defer func() {
		updatePortReleaseWait, updatePortRetryInterval = previousWait, previousInterval
	}()

	_, port := occupyTestPort(t)
	address := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	started := time.Now()
	listener, changed, err := listenForServer(address, true)
	if err != nil {
		t.Fatalf("fallback after update restart timeout: %v", err)
	}
	defer listener.Close()
	if !changed {
		t.Fatal("update restart did not report fallback after timeout")
	}
	if got := listener.Addr().(*net.TCPAddr).Port; got == port {
		t.Fatalf("fallback kept occupied port %d", port)
	}
	if elapsed := time.Since(started); elapsed < 70*time.Millisecond {
		t.Fatalf("update restart returned before grace period: %v", elapsed)
	}
}

func TestListenForServerRejectsInvalidPort(t *testing.T) {
	if listener, _, err := listenForServer("127.0.0.1:70000", false); err == nil {
		_ = listener.Close()
		t.Fatal("expected invalid port to fail")
	}
}

func TestValidateLoopbackListenAddress(t *testing.T) {
	for _, address := range []string{"127.0.0.1:8765", "localhost:8765", "[::1]:8765"} {
		if err := validateLoopbackListenAddress(address); err != nil {
			t.Errorf("address %q rejected: %v", address, err)
		}
	}
	for _, address := range []string{"0.0.0.0:8765", ":8765", "192.168.1.2:8765", "not-an-address"} {
		if err := validateLoopbackListenAddress(address); err == nil {
			t.Errorf("address %q unexpectedly accepted", address)
		}
	}
}

func TestShouldOpenBrowserAroundUpdateRestart(t *testing.T) {
	tests := []struct {
		name                                string
		noOpen, suppressed                  bool
		afterUpdate, usingRestart, fallback bool
		want                                bool
	}{
		{name: "normal startup", want: true},
		{name: "no-open flag", noOpen: true, want: false},
		{name: "same port update reloads existing tab", afterUpdate: true, usingRestart: true, suppressed: true, want: false},
		{name: "fallback after update opens new tab", afterUpdate: true, usingRestart: true, fallback: true, suppressed: true, want: true},
		{name: "update without inherited address opens tab", afterUpdate: true, suppressed: true, want: true},
		{name: "no-open still wins after fallback", noOpen: true, afterUpdate: true, fallback: true, suppressed: true, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shouldOpenBrowser(tt.noOpen, tt.suppressed, tt.afterUpdate, tt.usingRestart, tt.fallback); got != tt.want {
				t.Fatalf("shouldOpenBrowser() = %v, want %v (%s)", got, tt.want, fmt.Sprint(tt))
			}
		})
	}
}
