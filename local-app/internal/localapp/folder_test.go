package localapp

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenFolderEndpointOnlyOpensConfiguredDownloadDirectory(t *testing.T) {
	dir := t.TempDir()
	outDir := filepath.Join(dir, "downloads")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var opened string
	app, err := New(Options{
		Catalog: testState(), TokenPath: filepath.Join(dir, "token.json"), OutDir: outDir,
		DisableUpdateCheck: true, OpenFolder: func(path string) error { opened = path; return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/api/open-folder", nil)
	request.Header.Set("Origin", "http://127.0.0.1:8765")
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	app.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
	}
	var payload struct {
		Opened bool   `json:"opened"`
		Path   string `json:"path"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if !payload.Opened || payload.Path != outDir || opened != outDir {
		t.Fatalf("payload = %+v, opened = %q", payload, opened)
	}
}

func TestOpenFolderValidationAndErrors(t *testing.T) {
	dir := t.TempDir()
	outDir := filepath.Join(dir, "downloads")
	var openCalls int
	app, err := New(Options{
		Catalog: testState(), TokenPath: filepath.Join(dir, "token.json"), OutDir: outDir,
		DisableUpdateCheck: true, OpenFolder: func(string) error { openCalls++; return errors.New("no file manager") },
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := app.Handler()
	// The request path or body can never select an arbitrary folder.
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		request := httptest.NewRequest(method, "http://127.0.0.1:8765/api/open-folder", nil)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s status = %d", method, response.Code)
		}
	}
	post := func() *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/api/open-folder", nil)
		request.Header.Set("Origin", "http://127.0.0.1:8765")
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	// A missing download directory must not be created just to open it.
	response := post()
	if response.Code != http.StatusNotFound {
		t.Fatalf("missing directory status = %d, body = %s", response.Code, response.Body.String())
	}
	if _, err := os.Stat(outDir); !os.IsNotExist(err) {
		t.Fatalf("opening a missing directory created it: %v", err)
	}
	if openCalls != 0 {
		t.Fatalf("opener called %d times for a missing directory", openCalls)
	}
	if err := os.Mkdir(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	response = post()
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("opener failure status = %d, body = %s", response.Code, response.Body.String())
	}
	if openCalls != 1 {
		t.Fatalf("opener calls = %d, want 1", openCalls)
	}
	// Cross-origin requests cannot trigger the local file manager.
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/api/open-folder", nil)
	request.Header.Set("Origin", "https://evil.example")
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("cross-origin status = %d", response.Code)
	}
}
