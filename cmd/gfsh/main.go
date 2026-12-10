package main

import (
	"context"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"

	"gofastsh/internal/metrics"
	"gofastsh/internal/shell"
	"gofastsh/internal/shim"
	"gofastsh/internal/types"
	"gofastsh/internal/web"
	"gofastsh/internal/winproc"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	// Zero-overhead fast path for --version / --help probes (e.g., host tools checking bash version).
	if len(args) == 1 && (args[0] == "--version" || args[0] == "--help") {
		return shim.Execute(context.Background(), args, os.Stdin, os.Stdout, os.Stderr, nil, nil)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	runner := winproc.NewRunner()
	defer runner.Close()

	// Opt-in shim metrics (zero disk I/O by default so short-lived bash calls stay near OS floor).
	var recorder types.MetricsRecorder
	if os.Getenv("GOFASTSH_SHIM_METRICS") == "1" && os.Getenv("GOFASTSH_NO_METRICS") != "1" {
		recorder = metrics.NewWriteOnlyStore(defaultMetricsPath())
	}

	// Lazy web fetcher avoids net/http transport + UserCacheDir setup unless `fetch` is invoked.
	fetcher := &lazyFetcher{}

	// filter is intentionally nil: a transparent shell shim must preserve
	// exact raw stdout/stderr bytes without stripping or truncating output.
	eng := shell.NewEngine(runner, fetcher, nil, recorder)
	eng.SetOneShot(true)
	defer eng.Close()

	return shim.Execute(ctx, args, os.Stdin, os.Stdout, os.Stderr, eng, runner)
}

type lazyFetcher struct {
	once sync.Once
	f    *web.Fetcher
}

func (l *lazyFetcher) Fetch(ctx context.Context, opts types.FetchOptions) types.FetchResult {
	l.once.Do(func() {
		l.f = web.NewFetcher(defaultWebCacheDir())
	})
	return l.f.Fetch(ctx, opts)
}

func defaultMetricsPath() string {
	base, err := os.UserCacheDir()
	if err != nil || base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "gofastsh", "metrics.jsonl")
}

func defaultWebCacheDir() string {
	base, err := os.UserCacheDir()
	if err != nil || base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "gofastsh", "web-cache")
}
