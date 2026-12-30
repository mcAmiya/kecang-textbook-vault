package localapp

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func writeTestTarGz(t *testing.T, destination, name string, content []byte) {
	t.Helper()
	file, err := os.Create(destination)
	if err != nil {
		t.Fatal(err)
	}
	gzipWriter := gzip.NewWriter(file)
	tarWriter := tar.NewWriter(gzipWriter)
	if err := tarWriter.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tarWriter.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func writeTestZip(t *testing.T, destination, name string, content []byte) {
	t.Helper()
	file, err := os.Create(destination)
	if err != nil {
		t.Fatal(err)
	}
	writer := zip.NewWriter(file)
	header := &zip.FileHeader{Name: name, Method: zip.Deflate}
	header.SetMode(0o755)
	entry, err := writer.CreateHeader(header)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := entry.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateArchiveExtraction(t *testing.T) {
	t.Run("tar.gz", func(t *testing.T) {
		dir := t.TempDir()
		archive := filepath.Join(dir, "release.tar.gz")
		writeTestTarGz(t, archive, "kecang", []byte("new-binary"))
		destination := filepath.Join(dir, "out")
		if err := os.Mkdir(destination, 0o700); err != nil {
			t.Fatal(err)
		}
		staged, err := extractUpdateExecutable(archive, destination, "kecang-linux-amd64.tar.gz")
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(staged)
		if err != nil || string(data) != "new-binary" {
			t.Fatalf("staged binary = %q, err=%v", data, err)
		}
	})
	t.Run("zip", func(t *testing.T) {
		dir := t.TempDir()
		archive := filepath.Join(dir, "release.zip")
		writeTestZip(t, archive, "kecang.exe", []byte("windows-binary"))
		destination := filepath.Join(dir, "out")
		if err := os.Mkdir(destination, 0o700); err != nil {
			t.Fatal(err)
		}
		staged, err := extractUpdateExecutable(archive, destination, "kecang-windows-amd64.zip")
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(staged)
		if err != nil || string(data) != "windows-binary" {
			t.Fatalf("staged binary = %q, err=%v", data, err)
		}
	})
	t.Run("ignores other members", func(t *testing.T) {
		dir := t.TempDir()
		archive := filepath.Join(dir, "release.tar.gz")
		writeTestTarGz(t, archive, "../outside/kecang", []byte("not-ours"))
		destination := filepath.Join(dir, "out")
		if err := os.Mkdir(destination, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := extractUpdateExecutable(archive, destination, "kecang-linux-amd64.tar.gz"); err == nil {
			t.Fatal("archive without the exact release member must be rejected")
		}
		if _, err := os.Stat(filepath.Join(dir, "outside", "kecang")); !os.IsNotExist(err) {
			t.Fatalf("unexpected file extracted outside destination: %v", err)
		}
	})
	t.Run("truncated archive", func(t *testing.T) {
		dir := t.TempDir()
		archive := filepath.Join(dir, "bad.tar.gz")
		if err := os.WriteFile(archive, []byte("not a gzip archive"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := extractUpdateExecutable(archive, dir, "kecang-linux-amd64.tar.gz"); err == nil {
			t.Fatal("invalid archive must be rejected")
		}
	})
}

func TestUpdateDownloadDigestAndStatusErrors(t *testing.T) {
	payload := []byte("official release archive bytes")
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(payload)
	}))
	defer server.Close()

	destination := filepath.Join(t.TempDir(), "update.archive")
	if err := downloadUpdateArchive(context.Background(), server.Client(), server.URL+"/ok", "asset", digest, destination, nil); err != nil {
		t.Fatalf("valid download failed: %v", err)
	}
	got, err := os.ReadFile(destination)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("downloaded bytes mismatch: %v", err)
	}

	badDestination := filepath.Join(t.TempDir(), "bad.archive")
	if err := downloadUpdateArchive(context.Background(), server.Client(), server.URL+"/ok", "asset", strings.Repeat("0", 64), badDestination, nil); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("digest mismatch should fail with checksum error, got %v", err)
	}
	if err := downloadUpdateArchive(context.Background(), server.Client(), server.URL+"/missing", "asset", digest, filepath.Join(t.TempDir(), "missing.archive"), nil); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("unexpected HTTP status error = %v", err)
	}

	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		time.Sleep(200 * time.Millisecond)
	}))
	defer slow.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := downloadUpdateArchive(ctx, slow.Client(), slow.URL+"/slow", "asset", digest, filepath.Join(t.TempDir(), "slow.archive"), nil); err == nil || !strings.Contains(err.Error(), "超时") {
		t.Fatalf("slow download should report timeout, got %v", err)
	}
}

func TestUpdateVerifyExecutable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture is POSIX-only")
	}
	dir := t.TempDir()
	good := filepath.Join(dir, "good")
	if err := os.WriteFile(good, []byte("#!/bin/sh\nprintf 'v0.2.0\\n'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := verifyUpdateExecutable(context.Background(), good, "v0.2.0"); err != nil {
		t.Fatalf("matching self-check failed: %v", err)
	}
	if err := verifyUpdateExecutable(context.Background(), good, "v0.3.0"); err == nil {
		t.Fatal("version mismatch must fail self-check")
	}
	bad := filepath.Join(dir, "bad")
	if err := os.WriteFile(bad, []byte("#!/bin/sh\nexit 7\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := verifyUpdateExecutable(context.Background(), bad, "v0.2.0"); err == nil {
		t.Fatal("failing executable must not pass self-check")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestPrepareUpdateFromArchiveEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX self-check fixture")
	}
	dir := t.TempDir()
	current := filepath.Join(dir, "kecang")
	if err := os.WriteFile(current, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := []byte("#!/bin/sh\nprintf 'v0.2.0\\n'\n")
	archivePath := filepath.Join(dir, "fixture.tar.gz")
	writeTestTarGz(t, archivePath, "kecang", script)
	archive, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(archive)
	digest := hex.EncodeToString(sum[:])
	asset := updateAssetName(runtime.GOOS, runtime.GOARCH)
	url := "https://github.com/" + officialUpdateRepository + "/releases/download/v0.2.0/" + asset
	status := UpdateStatus{
		LatestVersion: "v0.2.0", Status: "available", Available: true, CanInstall: true,
		DownloadURL: url, DownloadName: asset, AssetSHA256: digest,
	}
	app := newUpdateTestApp(t, "http://127.0.0.1:1", "v0.1.1")
	app.updateInstallClient = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK, ContentLength: int64(len(archive)),
			Body: io.NopCloser(bytes.NewReader(archive)), Header: make(http.Header), Request: request,
		}, nil
	})}
	staged, cleanup, err := app.prepareUpdate(context.Background(), current, status, nil)
	if err != nil {
		t.Fatalf("prepare update: %v", err)
	}
	if cleanup == nil {
		t.Fatal("prepare must return cleanup for its staging directory")
	}
	data, err := os.ReadFile(staged)
	if err != nil || !bytes.Equal(data, script) {
		t.Fatalf("staged executable mismatch: %q, %v", data, err)
	}
	cleanup()
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatalf("cleanup did not remove staging directory: %v", err)
	}

	status.AssetSHA256 = strings.Repeat("0", 64)
	if _, _, err := app.prepareUpdate(context.Background(), current, status, nil); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("tampered archive must fail checksum, got %v", err)
	}
	data, _ = os.ReadFile(current)
	if string(data) != "old-binary" {
		t.Fatalf("old executable modified after failed preparation: %q", data)
	}
}

func TestUpdateInstallHTTPOrchestration(t *testing.T) {
	digest := strings.Repeat("ab", 32)
	asset := updateAssetName(runtime.GOOS, runtime.GOARCH)
	archiveURL := "https://github.com/" + officialUpdateRepository + "/releases/download/v0.2.0/" + asset
	releaseServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": "v0.2.0", "body": "release", "published_at": "2026-12-31T01:00:00Z",
			"assets": []map[string]string{{"name": asset, "browser_download_url": archiveURL, "digest": "sha256:" + digest}},
		})
	}))
	defer releaseServer.Close()
	app := newUpdateTestApp(t, releaseServer.URL, "v0.1.1")
	if status := app.CheckUpdate(context.Background(), true); !status.CanInstall {
		t.Fatalf("release with official URL and digest should be installable: %+v", status)
	}

	dir := t.TempDir()
	current := filepath.Join(dir, "kecang")
	if err := os.WriteFile(current, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	finish := make(chan struct{})
	var prepareCalls atomic.Int32
	app.updateExecutableFn = func() (string, error) { return current, nil }
	app.updatePrepareFn = func(ctx context.Context, executable string, status UpdateStatus, report updateProgressFunc) (string, func(), error) {
		prepareCalls.Add(1)
		report("downloading", 42, "正在下载更新包… 42%")
		close(started)
		<-finish
		staged := executable + ".new"
		if err := os.WriteFile(staged, []byte("new-binary"), 0o755); err != nil {
			return "", nil, err
		}
		return staged, nil, nil
	}
	ready := make(chan string, 1)
	app.updateReady = func(target string) { ready <- target }
	server := httptest.NewServer(app.Handler())
	defer server.Close()

	// An install request without a verified available release is rejected.
	empty := newUpdateTestApp(t, releaseServer.URL, "v0.1.1")
	emptyServer := httptest.NewServer(empty.Handler())
	defer emptyServer.Close()
	req, _ := http.NewRequest(http.MethodPost, emptyServer.URL+"/api/update/install", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", emptyServer.URL)
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusConflict {
		t.Fatalf("install without available release = HTTP %d, want 409", response.StatusCode)
	}

	postInstall := func() *http.Response {
		t.Helper()
		request, _ := http.NewRequest(http.MethodPost, server.URL+"/api/update/install", strings.NewReader("{}"))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Origin", server.URL)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	first := postInstall()
	if first.StatusCode != http.StatusAccepted {
		body, _ := io.ReadAll(first.Body)
		t.Fatalf("start install = HTTP %d: %s", first.StatusCode, body)
	}
	_ = first.Body.Close()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("installer did not start")
	}
	second := postInstall()
	if second.StatusCode != http.StatusOK {
		t.Fatalf("repeated install while active = HTTP %d, want 200", second.StatusCode)
	}
	_ = second.Body.Close()

	getStatus := func() UpdateStatus {
		t.Helper()
		response, err := http.Get(server.URL + "/api/update/status")
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var status UpdateStatus
		if err := json.NewDecoder(response.Body).Decode(&status); err != nil {
			t.Fatal(err)
		}
		return status
	}
	status := getStatus()
	if status.InstallState != "downloading" || status.InstallProgress != 42 || !strings.Contains(status.InstallMessage, "42%") {
		t.Fatalf("progress status = %+v", status)
	}
	if prepareCalls.Load() != 1 {
		t.Fatalf("concurrent install started %d prepare calls", prepareCalls.Load())
	}

	close(finish)
	select {
	case target := <-ready:
		if target != "v0.2.0" {
			t.Fatalf("restart target = %q", target)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("installer did not request restart")
	}
	status = getStatus()
	if status.InstallState != "restarting" {
		t.Fatalf("final status = %+v", status)
	}
	data, err := os.ReadFile(current)
	if err != nil || string(data) != "new-binary" {
		t.Fatalf("executable was not replaced: %q, %v", data, err)
	}
}

func TestUpdateInstallFailureKeepsOldExecutable(t *testing.T) {
	app := newUpdateTestApp(t, "http://127.0.0.1:1", "dev")
	app.updateState = UpdateStatus{
		CurrentVersion: "v0.1.1", LatestVersion: "v0.2.0", Available: true, Status: "available",
		CanInstall: true, DownloadURL: "https://github.com/" + officialUpdateRepository + "/releases/download/v0.2.0/" + updateAssetName(runtime.GOOS, runtime.GOARCH),
		DownloadName: updateAssetName(runtime.GOOS, runtime.GOARCH), AssetSHA256: strings.Repeat("ab", 32),
	}
	dir := t.TempDir()
	current := filepath.Join(dir, "kecang")
	if err := os.WriteFile(current, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	failed := make(chan struct{})
	app.updateExecutableFn = func() (string, error) { return current, nil }
	app.updatePrepareFn = func(ctx context.Context, executable string, status UpdateStatus, report updateProgressFunc) (string, func(), error) {
		close(failed)
		return "", nil, io.ErrUnexpectedEOF
	}
	_, code, message := app.startUpdateInstall()
	if code != http.StatusAccepted || message != "" {
		t.Fatalf("start install code=%d message=%q", code, message)
	}
	<-failed
	deadline := time.Now().Add(2 * time.Second)
	var status UpdateStatus
	for time.Now().Before(deadline) {
		status = app.withUpdateInstallProgress(app.updateState)
		if status.InstallState == "error" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if status.InstallState != "error" || !strings.Contains(status.InstallMessage, "旧版本仍可正常使用") {
		t.Fatalf("failed install status = %+v", status)
	}
	data, err := os.ReadFile(current)
	if err != nil || string(data) != "old-binary" {
		t.Fatalf("old executable changed on failed install: %q, %v", data, err)
	}
	// An error can be retried because it is not an active install state.
	if activeUpdateInstallState("error") {
		t.Fatal("error state must not block a retry")
	}
}
