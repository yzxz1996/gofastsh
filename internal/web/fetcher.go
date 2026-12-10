package web

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gofastsh/internal/digest"
	"gofastsh/internal/types"
)

const (
	defaultFetchTimeout = 20 * time.Second
	defaultCacheTTL     = 1 * time.Hour
	maxCacheEntries     = 64
	maxBodyBytes        = 2 * 1024 * 1024 // 2 MiB
	binaryProbeBytes    = 8192            // 8 KiB
)

// Compile-time check that Fetcher implements types.WebFetcher.
var _ types.WebFetcher = (*Fetcher)(nil)

type cacheEntry struct {
	URL           string    `json:"url"`
	FinalURL      string    `json:"final_url"`
	StatusCode    int       `json:"status_code"`
	ContentType   string    `json:"content_type"`
	RawBytes      int       `json:"raw_bytes"`
	RawBody       string    `json:"raw_body"`
	Markdown      string    `json:"markdown"`
	BodyTruncated bool      `json:"body_truncated,omitempty"`
	FetchedAt     time.Time `json:"fetched_at"`
}

type lruItem struct {
	key   string
	entry cacheEntry
}

// Fetcher performs SSRF-guarded HTTP/HTTPS fetching with 1-hour LRU+disk caching,
// binary protection, HTML-to-Markdown conversion, and SmartDigest slicing.
type Fetcher struct {
	cacheDir string
	ttl      time.Duration

	mu      sync.Mutex
	lruList *list.List
	lruMap  map[string]*list.Element
}

// NewFetcher constructs a Fetcher using cacheDir for on-disk JSON caching.
// If cacheDir is empty, it defaults to os.UserCacheDir()/gofastsh-web-cache
// (falling back to os.TempDir()/gofastsh-web-cache).
func NewFetcher(cacheDir string) *Fetcher {
	cacheDir = strings.TrimSpace(cacheDir)
	if cacheDir == "" {
		if base, err := os.UserCacheDir(); err == nil && base != "" {
			cacheDir = filepath.Join(base, "gofastsh-web-cache")
		} else {
			cacheDir = filepath.Join(os.TempDir(), "gofastsh-web-cache")
		}
	}
	return &Fetcher{
		cacheDir: cacheDir,
		ttl:      defaultCacheTTL,
		lruList:  list.New(),
		lruMap:   make(map[string]*list.Element, maxCacheEntries),
	}
}

// Fetch retrieves a web resource safely under SSRF controls, applies caching unless opts.Fresh is set,
// converts HTML to Markdown unless opts.Raw is set, and applies SmartDigest slicing.
func (f *Fetcher) Fetch(ctx context.Context, opts types.FetchOptions) types.FetchResult {
	start := time.Now()
	elapsedMs := func() float64 {
		return float64(time.Since(start).Microseconds()) / 1000.0
	}

	// Always validate URL against SSRF policy BEFORE consulting cache or network.
	parsedURL, err := ValidateURL(opts.URL, opts.AllowLoopback)
	if err != nil {
		return types.FetchResult{
			URL:        opts.URL,
			DurationMs: elapsedMs(),
			Error:      err.Error(),
		}
	}
	cacheKey := parsedURL.String()

	// Check 1-hour cache unless Fresh is requested.
	if !opts.Fresh {
		if entry, ok := f.getCache(cacheKey); ok {
			// Verify cached FinalURL also satisfies the current call's SSRF policy.
			if f.cachedFinalAllowed(parsedURL, entry.FinalURL, opts.AllowLoopback) {
				return buildFetchResult(opts, entry, true, elapsedMs())
			}
		}
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultFetchTimeout
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client, transport := newSafeHTTPClient(opts.AllowLoopback, timeout)
	defer transport.CloseIdleConnections()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, cacheKey, nil)
	if err != nil {
		return types.FetchResult{
			URL:        opts.URL,
			DurationMs: elapsedMs(),
			Error:      fmt.Sprintf("create request: %v", err),
		}
	}
	req.Header.Set("User-Agent", "gofastsh/1.0 (+https://local)")
	req.Header.Set("Accept", "text/html, application/xhtml+xml, text/markdown, text/plain;q=0.9, application/json;q=0.9, */*;q=0.5")

	resp, err := client.Do(req)
	if err != nil {
		return types.FetchResult{
			URL:        opts.URL,
			DurationMs: elapsedMs(),
			Error:      err.Error(),
		}
	}
	defer resp.Body.Close()

	// Cap body download at 2 MiB (+1 byte sentinel to detect truncation).
	limited := io.LimitReader(resp.Body, maxBodyBytes+1)
	body, readErr := io.ReadAll(limited)
	if readErr != nil {
		return types.FetchResult{
			URL:         opts.URL,
			FinalURL:    resp.Request.URL.String(),
			StatusCode:  resp.StatusCode,
			ContentType: resp.Header.Get("Content-Type"),
			DurationMs:  elapsedMs(),
			Error:       fmt.Sprintf("read body: %v", readErr),
		}
	}

	bodyTruncated := false
	if len(body) > maxBodyBytes {
		body = body[:maxBodyBytes]
		bodyTruncated = true
	}

	contentType := resp.Header.Get("Content-Type")
	finalURL := resp.Request.URL.String()

	// Detect binary data (NUL bytes in first 8 KiB or explicitly binary MIME types).
	if isBinaryResponse(contentType, body) {
		return types.FetchResult{
			URL:         opts.URL,
			FinalURL:    finalURL,
			StatusCode:  resp.StatusCode,
			ContentType: contentType,
			RawBytes:    len(body),
			DurationMs:  elapsedMs(),
			Error:       fmt.Sprintf("binary content detected (%s, %d bytes); refusing to dump binary payload", contentType, len(body)),
		}
	}

	rawText := string(body)
	markdown := rawText
	if isHTMLContent(contentType, body) {
		markdown = digest.HTMLToMarkdown(rawText)
	}

	entry := cacheEntry{
		URL:           cacheKey,
		FinalURL:      finalURL,
		StatusCode:    resp.StatusCode,
		ContentType:   contentType,
		RawBytes:      len(body),
		RawBody:       rawText,
		Markdown:      markdown,
		BodyTruncated: bodyTruncated,
		FetchedAt:     time.Now().UTC(),
	}

	// Cache successful (2xx/3xx) responses.
	if resp.StatusCode >= 200 && resp.StatusCode < 400 {
		f.putCache(cacheKey, entry)
	}

	return buildFetchResult(opts, entry, false, elapsedMs())
}

func buildFetchResult(opts types.FetchOptions, entry cacheEntry, cacheHit bool, durationMs float64) types.FetchResult {
	var distilled string
	var totalLines int
	var truncated bool

	if opts.Raw {
		distilled = entry.RawBody
		totalLines = countTextLines(entry.RawBody)
		truncated = entry.BodyTruncated
	} else {
		distilled, totalLines, truncated = digest.SmartDigest(entry.Markdown, opts)
		if entry.BodyTruncated {
			truncated = true
		}
	}

	return types.FetchResult{
		URL:         opts.URL,
		FinalURL:    entry.FinalURL,
		StatusCode:  entry.StatusCode,
		ContentType: entry.ContentType,
		RawBytes:    entry.RawBytes,
		Distilled:   distilled,
		TotalLines:  totalLines,
		CacheHit:    cacheHit,
		DurationMs:  durationMs,
		Truncated:   truncated,
	}
}

func countTextLines(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(strings.ReplaceAll(s, "\r\n", "\n"), "\n") + 1
}

func isBinaryResponse(contentType string, body []byte) bool {
	probeLen := len(body)
	if probeLen > binaryProbeBytes {
		probeLen = binaryProbeBytes
	}
	if probeLen > 0 && bytes.IndexByte(body[:probeLen], 0) >= 0 {
		return true
	}

	mediaType, _, _ := mime.ParseMediaType(contentType)
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType == "" {
		return false
	}
	if strings.HasPrefix(mediaType, "image/") ||
		strings.HasPrefix(mediaType, "audio/") ||
		strings.HasPrefix(mediaType, "video/") ||
		strings.HasPrefix(mediaType, "font/") {
		return true
	}
	switch mediaType {
	case "application/octet-stream", "application/pdf", "application/zip",
		"application/gzip", "application/x-gzip", "application/wasm",
		"application/x-tar", "application/x-7z-compressed", "application/vnd.ms-excel":
		return true
	}
	return false
}

func isHTMLContent(contentType string, body []byte) bool {
	mediaType, _, _ := mime.ParseMediaType(contentType)
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType == "text/html" || mediaType == "application/xhtml+xml" {
		return true
	}
	if mediaType != "" {
		return false
	}
	// Sniff when server omitted Content-Type.
	probeLen := len(body)
	if probeLen > 512 {
		probeLen = 512
	}
	if probeLen == 0 {
		return false
	}
	detected := strings.ToLower(http.DetectContentType(body[:probeLen]))
	return strings.HasPrefix(detected, "text/html")
}

func (f *Fetcher) cachedFinalAllowed(reqURL *url.URL, finalURL string, allowLoopback bool) bool {
	if finalURL == "" || finalURL == reqURL.String() {
		return true
	}
	fu, err := url.Parse(finalURL)
	if err != nil {
		return false
	}
	allow := allowLoopback
	if !sameOrigin(reqURL, fu) {
		allow = false
	}
	_, err = ValidateURL(finalURL, allow)
	return err == nil
}

func (f *Fetcher) cacheFilePath(key string) string {
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(f.cacheDir, hex.EncodeToString(sum[:])+".json")
}

func (f *Fetcher) getCache(key string) (cacheEntry, bool) {
	now := time.Now()

	f.mu.Lock()
	if elem, ok := f.lruMap[key]; ok {
		item := elem.Value.(*lruItem)
		if now.Sub(item.entry.FetchedAt) < f.ttl {
			f.lruList.MoveToFront(elem)
			entry := item.entry
			f.mu.Unlock()
			return entry, true
		}
		// Expired in-memory entry.
		f.lruList.Remove(elem)
		delete(f.lruMap, key)
	}
	f.mu.Unlock()

	// Fallback to disk JSON cache.
	if f.cacheDir == "" {
		return cacheEntry{}, false
	}
	path := f.cacheFilePath(key)
	raw, err := os.ReadFile(path)
	if err != nil {
		return cacheEntry{}, false
	}
	var entry cacheEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		_ = os.Remove(path)
		return cacheEntry{}, false
	}
	if now.Sub(entry.FetchedAt) >= f.ttl {
		_ = os.Remove(path)
		return cacheEntry{}, false
	}

	f.putMemory(key, entry)
	return entry, true
}

func (f *Fetcher) putCache(key string, entry cacheEntry) {
	f.putMemory(key, entry)
	if f.cacheDir == "" {
		return
	}
	if err := os.MkdirAll(f.cacheDir, 0o755); err != nil {
		return
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return
	}
	// Atomic write via temp file in cacheDir + rename.
	tmp, err := os.CreateTemp(f.cacheDir, "cache-*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	dest := f.cacheFilePath(key)
	// On Windows, os.Rename may fail if dest already exists in some edge cases; remove best-effort first.
	_ = os.Remove(dest)
	if err := os.Rename(tmpPath, dest); err != nil {
		_ = os.Remove(tmpPath)
	}
}

func (f *Fetcher) putMemory(key string, entry cacheEntry) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if elem, ok := f.lruMap[key]; ok {
		elem.Value.(*lruItem).entry = entry
		f.lruList.MoveToFront(elem)
		return
	}
	elem := f.lruList.PushFront(&lruItem{key: key, entry: entry})
	f.lruMap[key] = elem

	for f.lruList.Len() > maxCacheEntries {
		back := f.lruList.Back()
		if back == nil {
			break
		}
		evicted := back.Value.(*lruItem)
		delete(f.lruMap, evicted.key)
		f.lruList.Remove(back)
	}
}
