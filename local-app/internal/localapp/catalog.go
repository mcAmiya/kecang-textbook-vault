package localapp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// Site is the compiled public catalogue published by 课迹. 课藏 consumes only
// this public contract; it never scrapes the official catalogue or details API.
type Site struct {
	GeneratedAt string       `json:"generated_at"`
	Taxonomy    *Taxonomy    `json:"taxonomy,omitempty"`
	Books       []SourceBook `json:"books"`
}

type Taxonomy struct {
	Stages        []string            `json:"stages"`
	StageSubjects map[string][]string `json:"stage_subjects"`
	StageEditions map[string][]string `json:"stage_editions"`
}

type SourceBook struct {
	ID            string          `json:"id"`
	Active        bool            `json:"active"`
	FirstSeenAt   string          `json:"first_seen_at"`
	LastChangedAt string          `json:"last_changed_at"`
	WithdrawnAt   string          `json:"withdrawn_at,omitempty"`
	Metadata      SourceMetadata  `json:"metadata"`
	Versions      []SourceVersion `json:"versions"`
}

type SourceMetadata struct {
	Title             string `json:"title"`
	Stage             string `json:"stage"`
	Grade             string `json:"grade"`
	Subject           string `json:"subject"`
	Edition           string `json:"edition"`
	Volume            string `json:"volume"`
	Publisher         string `json:"publisher"`
	ISBN              string `json:"isbn"`
	CoverURL          string `json:"cover_url"`
	OfficialPDFURL    string `json:"official_pdf_url"`
	OriginalPDFName   string `json:"original_pdf_name"`
	ResourceType      string `json:"resource_type"`
	FileSize          int64  `json:"upstream_size"`
	MD5               string `json:"upstream_md5,omitempty"`
	UpstreamUpdatedAt string `json:"upstream_updated_at,omitempty"`
}

type SourceVersion struct {
	SourceURL         string `json:"source_url"`
	FileSize          int64  `json:"file_size"`
	MD5               string `json:"md5,omitempty"`
	UpstreamUpdatedAt string `json:"upstream_updated_at,omitempty"`
	FirstSeenAt       string `json:"first_seen_at"`
	Origin            string `json:"origin,omitempty"`
}

const maxCatalogBytes = 64 << 20

// ParseCatalog decodes the public catalog.json contract published by 课迹.
func ParseCatalog(raw []byte) (*Site, error) {
	var site Site
	if err := json.Unmarshal(raw, &site); err != nil {
		return nil, fmt.Errorf("解析课迹目录 JSON 失败: %w", err)
	}
	if strings.TrimSpace(site.GeneratedAt) == "" {
		return nil, fmt.Errorf("课迹目录缺少 generated_at")
	}
	if site.Books == nil {
		return nil, fmt.Errorf("课迹目录缺少 books")
	}
	return &site, nil
}

// LoadCatalog reads a 课迹 catalog from an http(s) URL or a local path. The
// document is public metadata, so no login credentials are ever attached.
func LoadCatalog(ctx context.Context, source string, client *http.Client) (*Site, error) {
	source = strings.TrimSpace(source)
	if source == "" {
		return nil, fmt.Errorf("课迹目录地址为空")
	}
	if strings.HasPrefix(source, "https://") || strings.HasPrefix(source, "http://") {
		if client == nil {
			client = &http.Client{Timeout: 20 * time.Second}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
		if err != nil {
			return nil, fmt.Errorf("课迹目录地址无效: %w", err)
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", "kecang-textbook-vault")
		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("获取课迹目录失败: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("获取课迹目录失败: HTTP %d", resp.StatusCode)
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalogBytes+1))
		if err != nil {
			return nil, fmt.Errorf("读取课迹目录失败: %w", err)
		}
		if len(raw) > maxCatalogBytes {
			return nil, fmt.Errorf("课迹目录超过 64 MiB 上限")
		}
		return ParseCatalog(raw)
	}
	raw, err := os.ReadFile(source)
	if err != nil {
		return nil, fmt.Errorf("读取课迹目录失败: %w", err)
	}
	return ParseCatalog(raw)
}
