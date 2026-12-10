package digest

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"gofastsh/internal/types"
)

func TestStripANSI(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "plain text fast path",
			in:   "hello world 123 中文",
			want: "hello world 123 中文",
		},
		{
			name: "CSI colors and cursor sequences",
			in:   "\x1b[1;31mERROR:\x1b[0m \x1b[32mok\x1b[2K\x1b[?25l done\x1b[?25h",
			want: "ERROR: ok done",
		},
		{
			name: "OSC BEL and ST sequences",
			in:   "\x1b]0;Window Title\x07before \x1b]8;;https://example.com\x1b\\link\x1b]8;;\x1b\\ after",
			want: "before link after",
		},
		{
			name: "charset and simple 2-byte escapes",
			in:   "\x1b(B\x1b=hello\x1b> \x1bMworld",
			want: "hello world",
		},
		{
			name: "unterminated OSC stops at newline",
			in:   "\x1b]0;broken title\nkeep this line",
			want: "\nkeep this line",
		},
		{
			name: "preserves UTF-8 multibyte text",
			in:   "\x1b[36m构建成功\x1b[0m — 日本語 🚀",
			want: "构建成功 — 日本語 🚀",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := StripANSI(tc.in)
			if got != tc.want {
				t.Fatalf("StripANSI(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestCollapseProgress(t *testing.T) {
	t.Run("carriage return overwrites keep final segment", func(t *testing.T) {
		in := "Start\r\nDownloading 10%\rDownloading 50%\rDownloading 100%\r\nDone!"
		got := CollapseProgress(in)
		want := "Start\nDownloading 100%\nDone!"
		if got != want {
			t.Fatalf("got:\n%q\nwant:\n%q", got, want)
		}
	})

	t.Run("consecutive progress bar spam collapses to final line", func(t *testing.T) {
		in := strings.Join([]string{
			"Fetching package...",
			"[##........] 20%",
			"[#####.....] 50%",
			"[########..] 80%",
			"[##########] 100%",
			"Downloading archive 10%",
			"Downloading archive 60%",
			"Downloading archive 100%",
			"Build complete.",
		}, "\n")
		got := CollapseProgress(in)
		if strings.Contains(got, "20%") || strings.Contains(got, "50%") || strings.Contains(got, "80%") {
			t.Fatalf("expected intermediate bar lines collapsed, got:\n%s", got)
		}
		if strings.Contains(got, "10%") || strings.Contains(got, "60%") {
			t.Fatalf("expected intermediate downloading lines collapsed, got:\n%s", got)
		}
		if !strings.Contains(got, "Downloading archive 100%") {
			t.Fatalf("expected final progress line kept, got:\n%s", got)
		}
		if !strings.Contains(got, "Fetching package...") || !strings.Contains(got, "Build complete.") {
			t.Fatalf("expected surrounding lines preserved, got:\n%s", got)
		}
	})

	t.Run("preserves diagnostic and coverage lines", func(t *testing.T) {
		in := "coverage: 82.4% of statements\nERROR: failed at 50%\nFAIL\tpkg/foo\t0.12s"
		got := CollapseProgress(in)
		if got != in {
			t.Fatalf("non-progress lines were altered:\ngot:  %q\nwant: %q", got, in)
		}
	})

	t.Run("fast path edge cases: bare CR, unicode bars, step fractions", func(t *testing.T) {
		if got := CollapseProgress("step 1\rstep 2\rstep 3"); got != "step 3" {
			t.Fatalf("bare CR without newline = %q, want %q", got, "step 3")
		}
		uni := "██░░░░░░ 25%\n████░░░░ 50%\n████████ 100%"
		gotUni := CollapseProgress(uni)
		if strings.Contains(gotUni, "25%") || strings.Contains(gotUni, "50%") || !strings.Contains(gotUni, "100%") {
			t.Fatalf("unicode bar collapse failed: %q", gotUni)
		}
		steps := "[1/3] compiling a\n[2/3] compiling b\n[3/3] compiling c"
		gotSteps := CollapseProgress(steps)
		if strings.Contains(gotSteps, "[1/3]") || strings.Contains(gotSteps, "[2/3]") || !strings.Contains(gotSteps, "[3/3]") {
			t.Fatalf("step fraction collapse failed: %q", gotSteps)
		}
	})
}

func TestCleanAndTrimFitsBudget(t *testing.T) {
	f := NewFilter(t.TempDir())
	stdout := "\x1b[32mStep 1\x1b[0m\nLoading 10%\rLoading 100%\nOK"
	stderr := "\x1b[33mwarn\x1b[0m"

	out, errOut, truncated, spill, saved := f.CleanAndTrim(stdout, stderr, 1024)
	if truncated {
		t.Fatalf("expected truncated=false")
	}
	if spill != "" {
		t.Fatalf("expected empty spillPath, got %q", spill)
	}
	if out != "Step 1\nLoading 100%\nOK" {
		t.Fatalf("unexpected cleanOut: %q", out)
	}
	if errOut != "warn" {
		t.Fatalf("unexpected cleanErr: %q", errOut)
	}
	if saved <= 0 {
		t.Fatalf("expected positive bytesSaved, got %d", saved)
	}
}

func TestCleanAndTrimErrorPreservingAndSpill(t *testing.T) {
	spillDir := t.TempDir()
	f := NewFilter(spillDir)

	var lines []string
	lines = append(lines, "HEADER-LINE-001: starting build")
	lines = append(lines, "HEADER-LINE-002: config loaded")
	for i := 0; i < 120; i++ {
		lines = append(lines, fmt.Sprintf("info noise line %03d compiling module alpha beta gamma delta", i))
	}
	lines = append(lines, "main.go:42: undefined: missingSymbol")
	lines = append(lines, "panic: runtime error: index out of range [5] with length 3")
	lines = append(lines, "FAIL\tgofastsh/internal/demo\t0.231s")
	for i := 0; i < 120; i++ {
		lines = append(lines, fmt.Sprintf("more verbose noise line %03d linking objects epsilon zeta", i))
	}
	lines = append(lines, "TAIL-LINE-FINAL: exit status 1")

	full := strings.Join(lines, "\n")
	maxBytes := 1500
	cleanOut, cleanErr, truncated, spillPath, saved := f.CleanAndTrim(full, "", maxBytes)

	if !truncated {
		t.Fatalf("expected truncated=true")
	}
	if cleanErr != "" {
		t.Fatalf("expected empty cleanErr, got %q", cleanErr)
	}
	if len(cleanOut) > maxBytes {
		t.Fatalf("cleanOut len %d exceeds maxBytes %d", len(cleanOut), maxBytes)
	}
	if saved <= 0 {
		t.Fatalf("expected bytesSaved > 0, got %d", saved)
	}
	if spillPath == "" {
		t.Fatalf("expected non-empty spillPath")
	}
	if filepath.Dir(spillPath) != filepath.Clean(spillDir) {
		t.Fatalf("spillPath %q not inside %q", spillPath, spillDir)
	}

	// Verify spill file contains the complete cleaned output.
	spilledBytes, err := os.ReadFile(spillPath)
	if err != nil {
		t.Fatalf("failed reading spill file: %v", err)
	}
	if string(spilledBytes) != full {
		t.Fatalf("spill file content mismatch: got %d bytes, want %d bytes", len(spilledBytes), len(full))
	}

	// Verify error-preserving smart trim retained head, middle diagnostics, tail, and spill marker.
	for _, mustContain := range []string{
		"HEADER-LINE-001",
		"main.go:42: undefined: missingSymbol",
		"panic: runtime error",
		"FAIL\tgofastsh/internal/demo",
		"TAIL-LINE-FINAL",
		spillPath,
		fmt.Sprintf("%d lines", len(lines)),
	} {
		if !strings.Contains(cleanOut, mustContain) {
			t.Errorf("trimmed output missing %q\n--- OUTPUT ---\n%s", mustContain, cleanOut)
		}
	}
}

func TestCleanAndTrimDefaultMaxBytesAndSingleHugeLine(t *testing.T) {
	f := NewFilter(t.TempDir())

	// Default maxBytes when <= 0 is 16384.
	hugeLine := strings.Repeat("中文A", 10000) // 70000 bytes, single line
	cleanOut, _, truncated, spillPath, _ := f.CleanAndTrim(hugeLine, "", 0)
	if !truncated {
		t.Fatalf("expected truncated=true for >16384 output with maxBytes=0")
	}
	if len(cleanOut) > defaultMaxOutputBytes {
		t.Fatalf("expected len <= %d, got %d", defaultMaxOutputBytes, len(cleanOut))
	}
	if !utf8.ValidString(cleanOut) {
		t.Fatalf("trimmed UTF-8 output is invalid UTF-8")
	}
	if spillPath == "" {
		t.Fatalf("expected spillPath to be set")
	}
}

func TestHTMLToMarkdown(t *testing.T) {
	rawHTML := `<!doctype html>
<html>
<head>
  <title>Ignored Head Title</title>
  <style>body { color: red; }</style>
  <script>console.log("should not appear");</script>
</head>
<body>
  <nav><a href="/home">Nav Home</a></nav>
  <aside>Sidebar promo text</aside>
  <main>
    <h1>Project Overview</h1>
    <p>Welcome to <strong>gofastsh</strong>, a fast shell with <code>zero-cgo</code> support and <a href="https://example.com/docs">docs</a>.</p>
    <noscript>Enable JS</noscript>
    <svg><text>SVG Noise</text></svg>
    <iframe src="https://ads.example.com">Iframe text</iframe>
    <template><p>Hidden template</p></template>

    <h2>Features</h2>
    <ul>
      <li>Fast Tier-0 built-ins</li>
      <li>SSRF-safe fetch
        <ol>
          <li>Blocks private IPs</li>
          <li>Downgrades cross-origin redirects</li>
        </ol>
      </li>
    </ul>

    <blockquote>
      <p>Keep output compact and deterministic.</p>
    </blockquote>

    <h3>Example Code</h3>
    <pre><code class="language-go">package main

func main() {
    println("hi")
}
</code></pre>

    <table>
      <thead><tr><th>Tier</th><th>Speed</th></tr></thead>
      <tbody>
        <tr><td>Tier-0</td><td>&lt;1ms</td></tr>
        <tr><td>Tier-1</td><td>~5ms</td></tr>
      </tbody>
    </table>
  </main>
  <footer>Copyright 2026</footer>
</body>
</html>`

	md := HTMLToMarkdown(rawHTML)

	// Must NOT contain boilerplate tags.
	for _, forbidden := range []string{
		"Ignored Head Title",
		"color: red",
		"should not appear",
		"Nav Home",
		"Sidebar promo",
		"Enable JS",
		"SVG Noise",
		"Iframe text",
		"Hidden template",
		"Copyright 2026",
	} {
		if strings.Contains(md, forbidden) {
			t.Errorf("HTMLToMarkdown leaked skipped tag content %q:\n%s", forbidden, md)
		}
	}

	// Must contain expected Markdown structures.
	for _, expected := range []string{
		"# Project Overview",
		"**gofastsh**",
		"`zero-cgo`",
		"[docs](https://example.com/docs)",
		"## Features",
		"- Fast Tier-0 built-ins",
		"- SSRF-safe fetch",
		"  1. Blocks private IPs",
		"  2. Downgrades cross-origin redirects",
		"> Keep output compact and deterministic.",
		"### Example Code",
		"```go\npackage main",
		"| Tier | Speed |",
		"| --- | --- |",
		"| Tier-0 | <1ms |",
	} {
		if !strings.Contains(md, expected) {
			t.Errorf("HTMLToMarkdown missing %q\n--- MARKDOWN ---\n%s", expected, md)
		}
	}

	if strings.Contains(md, "\n\n\n") {
		t.Errorf("HTMLToMarkdown did not collapse excessive blank lines:\n%s", md)
	}
}

func buildSampleLargeMarkdown() string {
	var b strings.Builder
	b.WriteString("# GoFastSh Reference Manual\n\n")
	b.WriteString("GoFastSh accelerates developer workflows on Windows with built-in commands.\n\n")

	b.WriteString("## Installation\n\n")
	b.WriteString("Download the prebuilt binary or compile with Go 1.26.\n")
	b.WriteString("```bash\n")
	b.WriteString("# comment inside code fence should not be treated as heading\n")
	b.WriteString("go build ./cmd/gofastsh\n")
	b.WriteString("```\n\n")
	for i := 1; i <= 25; i++ {
		fmt.Fprintf(&b, "- Installation detail %02d: verify PATH and permissions for local setup.\n", i)
	}
	b.WriteString("\n")

	b.WriteString("## Security Model\n\n")
	b.WriteString("Strict SSRF protection blocks private networks and cloud IMDS endpoints.\n")
	b.WriteString("### DNS Rebinding Defense\n\n")
	b.WriteString("The custom DialContext resolves DNS immediately before connecting and checks every IP.\n")
	for i := 1; i <= 25; i++ {
		fmt.Fprintf(&b, "Security rule %02d explains how redirect origin downgrading prevents internal pivots.\n", i)
	}
	b.WriteString("\n")

	b.WriteString("## Caching & Telemetry\n\n")
	b.WriteString("Responses are cached for one hour in a 64-entry LRU and persisted to disk.\n")
	b.WriteString("Metrics never store raw command arguments, keeping audit logs privacy-safe.\n")
	for i := 1; i <= 25; i++ {
		fmt.Fprintf(&b, "Telemetry metric %02d tracks tier distribution, bytes saved, and latency histograms.\n", i)
	}
	return b.String()
}

func TestSmartDigestAllModes(t *testing.T) {
	doc := buildSampleLargeMarkdown()
	docLines := strings.Split(doc, "\n")

	t.Run("1. Lines mode exact range", func(t *testing.T) {
		out, total, trunc := SmartDigest(doc, types.FetchOptions{Lines: "5-10"})
		if total != len(docLines) {
			t.Fatalf("totalLines = %d, want %d", total, len(docLines))
		}
		if trunc {
			t.Fatalf("expected truncated=false for small slice")
		}
		if !strings.HasPrefix(out, "L5: ## Installation") {
			t.Fatalf("expected L5 heading, got:\n%s", out)
		}
		if !strings.Contains(out, "L10: go build ./cmd/gofastsh") {
			t.Fatalf("expected L10 code line, got:\n%s", out)
		}
		if strings.Contains(out, "L11:") || strings.Contains(out, "L4:") {
			t.Fatalf("unexpected lines outside range 5-10:\n%s", out)
		}
	})

	t.Run("2. Section mode matches heading until same/higher level", func(t *testing.T) {
		out, _, trunc := SmartDigest(doc, types.FetchOptions{Section: "security model"})
		if trunc {
			t.Fatalf("expected truncated=false within default 8800 budget")
		}
		if !strings.Contains(out, "## Security Model") {
			t.Fatalf("missing matched heading:\n%s", out)
		}
		if !strings.Contains(out, "### DNS Rebinding Defense") {
			t.Fatalf("expected child heading included inside Security Model:\n%s", out)
		}
		if strings.Contains(out, "## Caching & Telemetry") || strings.Contains(out, "## Installation") {
			t.Fatalf("section leaked into adjacent sibling headings:\n%s", out)
		}
	})

	t.Run("3. Find mode case-insensitive with +/-1 context", func(t *testing.T) {
		out, _, _ := SmartDigest(doc, types.FetchOptions{Find: "IMDS ENDPOINTS"})
		if !strings.Contains(out, "Strict SSRF protection blocks private networks and cloud IMDS endpoints.") {
			t.Fatalf("missing matching line:\n%s", out)
		}
		// Should include +/-1 context lines around the match.
		if !strings.Contains(out, "### DNS Rebinding Defense") {
			t.Fatalf("missing +1 context line:\n%s", out)
		}
	})

	t.Run("4. Query mode multi-term keyword scoring", func(t *testing.T) {
		out, _, _ := SmartDigest(doc, types.FetchOptions{Query: "LRU privacy-safe telemetry", MaxChars: 1200})
		if !strings.Contains(out, "64-entry LRU") {
			t.Fatalf("expected top-scoring caching/telemetry paragraph, got:\n%s", out)
		}
		if !strings.Contains(out, "L") {
			t.Fatalf("expected line numbers in query output:\n%s", out)
		}
	})

	t.Run("5a. Default mode small doc returns line-numbered directly", func(t *testing.T) {
		small := "# Short Doc\n\nJust two lines."
		out, total, trunc := SmartDigest(small, types.FetchOptions{MaxChars: 500})
		if total != 3 {
			t.Fatalf("totalLines = %d, want 3", total)
		}
		if trunc {
			t.Fatalf("expected truncated=false for small doc")
		}
		want := "L1: # Short Doc\nL2: \nL3: Just two lines."
		if out != want {
			t.Fatalf("got:\n%q\nwant:\n%q", out, want)
		}
	})

	t.Run("5b. Default mode large doc emits Structural Map strictly <= MaxChars", func(t *testing.T) {
		maxChars := 900
		out, total, trunc := SmartDigest(doc, types.FetchOptions{MaxChars: maxChars})
		if total != len(docLines) {
			t.Fatalf("totalLines = %d, want %d", total, len(docLines))
		}
		if !trunc {
			t.Fatalf("expected truncated=true when exceeding MaxChars")
		}
		if len(out) > maxChars {
			t.Fatalf("Structural Map len %d exceeds MaxChars %d:\n%s", len(out), maxChars, out)
		}
		// Must show headings with exact line ranges, stats, and drill-in hints, and ignore fenced # comment.
		for _, expected := range []string{
			"Structural Map",
			"# GoFastSh Reference Manual (L1-",
			"## Installation (L5-",
			"## Security Model",
			"### DNS Rebinding Defense",
			"## Caching & Telemetry",
			"--section",
			"--query",
			"--lines",
		} {
			if !strings.Contains(out, expected) {
				t.Errorf("Structural Map missing %q:\n%s", expected, out)
			}
		}
		if strings.Contains(out, "comment inside code fence") {
			t.Errorf("fenced code comment was mistakenly treated as heading:\n%s", out)
		}
	})
}
