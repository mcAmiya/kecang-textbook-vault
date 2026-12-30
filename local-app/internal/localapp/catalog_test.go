package localapp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmbeddedKejiSnapshotFollowsPublicContract(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "catalog.snapshot.json"))
	if err != nil {
		t.Fatal(err)
	}
	site, err := ParseCatalog(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(site.Books) != 2586 {
		t.Fatalf("books = %d, want 2586", len(site.Books))
	}
	if site.GeneratedAt == "" || site.Taxonomy == nil || len(site.Taxonomy.Stages) != 6 {
		t.Fatalf("bad snapshot identity/taxonomy: %q %+v", site.GeneratedAt, site.Taxonomy)
	}
	versions := 0
	for _, book := range site.Books {
		if book.ID == "" || book.Metadata.Title == "" || !book.Active || len(book.Versions) == 0 {
			t.Fatalf("incomplete book at the public boundary: %+v", book)
		}
		for _, version := range book.Versions {
			if version.SourceURL == "" || !strings.HasPrefix(version.SourceURL, "https://") || version.FileSize <= 0 {
				t.Fatalf("invalid version for %s: %+v", book.ID, version)
			}
			versions++
		}
	}
	if versions != 5770 {
		t.Fatalf("versions = %d, want 5770", versions)
	}
}

func TestLoadCatalogOnlyReadsPublicKejiDocument(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-ND-AUTH") != "" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("catalogue download must not carry credentials")
		}
		_, _ = w.Write([]byte(`{"generated_at":"2026-12-30T00:00:00Z","books":[{"id":"b","active":true,"versions":[]}]}`))
	}))
	defer server.Close()
	site, err := LoadCatalog(context.Background(), server.URL+"/data/catalog.json", server.Client())
	if err != nil || len(site.Books) != 1 || site.Books[0].ID != "b" {
		t.Fatalf("load error = %v, site = %+v", err, site)
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "private", http.StatusForbidden)
	}))
	defer bad.Close()
	if _, err := LoadCatalog(context.Background(), bad.URL, bad.Client()); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("unexpected non-200 error: %v", err)
	}
	if _, err := ParseCatalog([]byte(`{"books":[]}`)); err == nil {
		t.Fatal("catalog without generated_at was accepted")
	}
	if _, err := ParseCatalog([]byte(`{"generated_at":"x"}`)); err == nil {
		t.Fatal("catalog without books was accepted")
	}
}
