package web

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"gofastsh/internal/types"
)

func TestIsBlockedIP(t *testing.T) {
	tests := []struct {
		ip            string
		allowLoopback bool
		wantBlocked   bool
	}{
		// Cloud IMDS & link-local
		{"169.254.169.254", false, true},
		{"169.254.169.254", true, true},
		{"169.254.0.1", true, true},
		// RFC1918
		{"10.0.0.1", false, true},
		{"10.0.0.1", true, true},
		{"172.16.0.1", false, true},
		{"172.31.255.254", true, true},
		{"192.168.1.1", false, true},
		{"192.168.1.1", true, true},
		// CGNAT 100.64.0.0/10
		{"100.64.0.1", false, true},
		{"100.127.255.254", true, true},
		// Unspecified & multicast
		{"0.0.0.0", true, true},
		{"::", true, true},
		{"224.0.0.1", true, true},
		{"ff02::1", true, true},
		// IPv6 ULA & link-local
		{"fc00::1", true, true},
		{"fd12:3456:789a::1", true, true},
		{"fe80::1", false, true},
		{"fe80::1", true, true},
		// IPv4-mapped IPv6 unwrapped!
		{"::ffff:127.0.0.1", false, true},
		{"::ffff:127.0.0.1", true, false},
		{"::ffff:169.254.169.254", true, true},
		{"::ffff:10.0.0.1", true, true},
		// Loopback
		{"127.0.0.1", false, true},
		{"127.0.0.1", true, false},
		{"::1", false, true},
		{"::1", true, false},
		// Public IPs allowed
		{"8.8.8.8", false, false},
		{"93.184.216.34", false, false},
		{"172.32.0.1", false, false},
		{"100.63.255.255", false, false},
		{"2606:2800:220:1:248:1893:25c8:1946", false, false},
	}

	for _, tc := range tests {
		ip := net.ParseIP(tc.ip)
		if ip == nil {
			t.Fatalf("failed to parse test IP %q", tc.ip)
		}
		got := IsBlockedIP(ip, tc.allowLoopback)
		if got != tc.wantBlocked {
			t.Errorf("IsBlockedIP(%s, allowLoopback=%v) = %v, want %v", tc.ip, tc.allowLoopback, got, tc.wantBlocked)
		}
	}

	if !IsBlockedIP(nil, true) {
		t.Errorf("IsBlockedIP(nil, true) should return true")
	}
}

func TestValidateURL(t *testing.T) {
	blocked := []struct {
		raw           string
		allowLoopback bool
	}{
		{"", false},
		{"file:///etc/passwd", true},
		{"ftp://example.com/file", true},
		{"gopher://127.0.0.1:70/", true},
		{"http://service.local/api", true},
		{"http://metadata.google.internal/computeMetadata/v1/", true},
		{"http://localhost:8080/", false},
		{"http://api.localhost./", false},
		{"http://127.0.0.1:8080/", false},
		{"http://[::1]:8080/", false},
		{"http://[::ffff:127.0.0.1]/", false},
		{"http://169.254.169.254/latest/meta-data/", true},
		{"http://10.0.0.5/", true},
		{"http://192.168.0.1/", true},
		// Obfuscated numeric / hex / octal / shorthand IPv4 bypass attempts
		{"http://2130706433/", false},
		{"http://2852039166/", true}, // 169.254.169.254 in decimal
		{"http://0x7f000001/", false},
		{"http://0177.0.0.1/", false},
		{"http://127.1/", false},
		{"http://10.1/", true},
	}

	for _, tc := range blocked {
		if u, err := ValidateURL(tc.raw, tc.allowLoopback); err == nil {
			t.Errorf("ValidateURL(%q, allowLoopback=%v) unexpectedly succeeded: %v", tc.raw, tc.allowLoopback, u)
		}
	}

	allowed := []struct {
		raw           string
		allowLoopback bool
	}{
		{"https://example.com/docs", false},
		{"http://127.0.0.1:8080/health", true},
		{"http://localhost:3000/", true},
		{"http://[::1]:8080/", true},
	}
	for _, tc := range allowed {
		if _, err := ValidateURL(tc.raw, tc.allowLoopback); err != nil {
			t.Errorf("ValidateURL(%q, allowLoopback=%v) unexpected error: %v", tc.raw, tc.allowLoopback, err)
		}
	}
}

func TestFetcherLoopbackPolicy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("loopback ok"))
	}))
	defer srv.Close()

	f := NewFetcher(t.TempDir())
	ctx := context.Background()

	// Blocked when AllowLoopback == false.
	resBlocked := f.Fetch(ctx, types.FetchOptions{
		URL:           srv.URL,
		AllowLoopback: false,
	})
	if resBlocked.Error == "" {
		t.Fatalf("expected SSRF error when AllowLoopback=false, got success: %+v", resBlocked)
	}

	// Allowed when AllowLoopback == true.
	resAllowed := f.Fetch(ctx, types.FetchOptions{
		URL:           srv.URL,
		AllowLoopback: true,
	})
	if resAllowed.Error != "" {
		t.Fatalf("unexpected error when AllowLoopback=true: %s", resAllowed.Error)
	}
	if resAllowed.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resAllowed.StatusCode)
	}
	if !strings.Contains(resAllowed.Distilled, "loopback ok") {
		t.Fatalf("unexpected distilled content: %q", resAllowed.Distilled)
	}

	// Cache must NOT leak loopback content if later called with AllowLoopback == false!
	resBlockedAfterCache := f.Fetch(ctx, types.FetchOptions{
		URL:           srv.URL,
		AllowLoopback: false,
	})
	if resBlockedAfterCache.Error == "" {
		t.Fatalf("expected SSRF error even after URL was cached with AllowLoopback=true")
	}
}

func TestFetcherHTMLDistillCacheAndDrilldown(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		var html strings.Builder
		html.WriteString("<html><head><script>alert(1)</script></head><body>")
		html.WriteString("<nav>Menu</nav><main>")
		html.WriteString("<h1>Widget Docs</h1><p>Introduction paragraph explaining Widget architecture.</p>")
		html.WriteString("<h2>Installation</h2><p>Run <code>go install widget</code> to set up.</p>")
		for i := 1; i <= 30; i++ {
			fmt.Fprintf(&html, "<p>Install step %02d configures environment variables cleanly.</p>", i)
		}
		html.WriteString("<h2>Configuration</h2><p>Set <code>WIDGET_MODE=fast</code> for production.</p>")
		for i := 1; i <= 30; i++ {
			fmt.Fprintf(&html, "<p>Configuration option %02d adjusts concurrency and timeouts.</p>", i)
		}
		html.WriteString("</main><footer>Footer noise</footer></body></html>")
		_, _ = w.Write([]byte(html.String()))
	}))
	defer srv.Close()

	cacheDir := t.TempDir()
	f := NewFetcher(cacheDir)
	ctx := context.Background()

	// 1. Initial fetch -> network miss, distilled HTML->Markdown + Structural Map.
	res1 := f.Fetch(ctx, types.FetchOptions{
		URL:           srv.URL,
		AllowLoopback: true,
		MaxChars:      900,
	})
	if res1.Error != "" {
		t.Fatalf("first fetch failed: %s", res1.Error)
	}
	if res1.CacheHit {
		t.Fatalf("expected CacheHit=false on first fetch")
	}
	if !res1.Truncated {
		t.Fatalf("expected Truncated=true on small MaxChars structural map")
	}
	if !strings.Contains(res1.Distilled, "Structural Map") || !strings.Contains(res1.Distilled, "## Configuration") {
		t.Fatalf("expected structural map with Configuration heading, got:\n%s", res1.Distilled)
	}
	if strings.Contains(res1.Distilled, "alert(1)") || strings.Contains(res1.Distilled, "Footer noise") {
		t.Fatalf("HTML boilerplate leaked into distilled output:\n%s", res1.Distilled)
	}
	if hits.Load() != 1 {
		t.Fatalf("server hits = %d, want 1", hits.Load())
	}

	// 2. Second fetch with --section drilldown -> cache hit, ZERO network requests!
	res2 := f.Fetch(ctx, types.FetchOptions{
		URL:           srv.URL,
		AllowLoopback: true,
		Section:       "Configuration",
	})
	if res2.Error != "" {
		t.Fatalf("section drilldown failed: %s", res2.Error)
	}
	if !res2.CacheHit {
		t.Fatalf("expected CacheHit=true on second fetch")
	}
	if hits.Load() != 1 {
		t.Fatalf("expected no network call on cache hit, server hits = %d", hits.Load())
	}
	if !strings.Contains(res2.Distilled, "WIDGET_MODE=fast") {
		t.Fatalf("section drilldown missing expected body:\n%s", res2.Distilled)
	}

	// 3. Third fetch with --lines drilldown on a brand-new Fetcher (verifies disk JSON cache!).
	f2 := NewFetcher(cacheDir)
	res3 := f2.Fetch(ctx, types.FetchOptions{
		URL:           srv.URL,
		AllowLoopback: true,
		Lines:         "1-5",
	})
	if res3.Error != "" {
		t.Fatalf("lines drilldown from disk cache failed: %s", res3.Error)
	}
	if !res3.CacheHit {
		t.Fatalf("expected disk CacheHit=true on fresh Fetcher instance")
	}
	if hits.Load() != 1 {
		t.Fatalf("expected disk cache hit without network call, server hits = %d", hits.Load())
	}
	if !strings.Contains(res3.Distilled, "L1: # Widget Docs") {
		t.Fatalf("unexpected L1-5 drilldown:\n%s", res3.Distilled)
	}

	// 4. Fresh=true bypasses cache and hits server again.
	res4 := f.Fetch(ctx, types.FetchOptions{
		URL:           srv.URL,
		AllowLoopback: true,
		Fresh:         true,
		Raw:           true,
	})
	if res4.Error != "" {
		t.Fatalf("fresh raw fetch failed: %s", res4.Error)
	}
	if res4.CacheHit {
		t.Fatalf("expected CacheHit=false when Fresh=true")
	}
	if hits.Load() != 2 {
		t.Fatalf("expected 2 server hits after Fresh=true, got %d", hits.Load())
	}
	if !strings.Contains(res4.Distilled, "<h1>Widget Docs</h1>") {
		t.Fatalf("expected raw HTML when Raw=true, got:\n%s", res4.Distilled)
	}
}

func TestFetcherCrossOriginRedirectToLoopbackBlocked(t *testing.T) {
	var targetHits atomic.Int32
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("INTERNAL SECRET"))
	}))
	defer targetSrv.Close()

	// Origin server on a different loopback port redirects cross-origin to targetSrv.
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cross-origin":
			http.Redirect(w, r, targetSrv.URL+"/secret", http.StatusFound)
		case "/same-origin":
			http.Redirect(w, r, "/final", http.StatusFound)
		case "/final":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("same origin ok"))
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		}
	}))
	defer originSrv.Close()

	f := NewFetcher(t.TempDir())
	ctx := context.Background()

	// 1. Cross-origin redirect (different port -> different origin) downgrades allowLoopback to false -> BLOCKED!
	resCross := f.Fetch(ctx, types.FetchOptions{
		URL:           originSrv.URL + "/cross-origin",
		AllowLoopback: true,
	})
	if resCross.Error == "" {
		t.Fatalf("expected cross-origin redirect to loopback to be blocked, got: %+v", resCross)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("target loopback server was contacted %d times despite SSRF redirect block!", targetHits.Load())
	}

	// 2. Same-origin redirect with AllowLoopback=true succeeds!
	resSame := f.Fetch(ctx, types.FetchOptions{
		URL:           originSrv.URL + "/same-origin",
		AllowLoopback: true,
	})
	if resSame.Error != "" {
		t.Fatalf("same-origin redirect failed unexpectedly: %s", resSame.Error)
	}
	if !strings.Contains(resSame.Distilled, "same origin ok") {
		t.Fatalf("unexpected same-origin result: %q", resSame.Distilled)
	}

	// 3. Infinite redirect loop blocked after 5 hops.
	resLoop := f.Fetch(ctx, types.FetchOptions{
		URL:           originSrv.URL + "/loop",
		AllowLoopback: true,
	})
	if resLoop.Error == "" {
		t.Fatalf("expected redirect loop to fail after 5 hops")
	}
}

func TestFetcherRefusesBinaryPayload(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain") // intentionally deceptive content-type
		_, _ = w.Write([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d})
	}))
	defer srv.Close()

	f := NewFetcher(t.TempDir())
	res := f.Fetch(context.Background(), types.FetchOptions{
		URL:           srv.URL,
		AllowLoopback: true,
	})
	if res.Error == "" {
		t.Fatalf("expected binary NUL-byte payload to be refused")
	}
	if !strings.Contains(strings.ToLower(res.Error), "binary") {
		t.Fatalf("expected binary error message, got: %q", res.Error)
	}
}
