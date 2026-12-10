package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"gofastsh/internal/digest"
	"gofastsh/internal/doctor"
	"gofastsh/internal/install"
	"gofastsh/internal/mcp"
	"gofastsh/internal/metrics"
	"gofastsh/internal/shell"
	"gofastsh/internal/types"
	"gofastsh/internal/ui"
	"gofastsh/internal/web"
	"gofastsh/internal/winproc"
)

const version = "0.1.0"

func main() {
	os.Exit(runMain(os.Args[1:]))
}

func runMain(args []string) int {
	if len(args) == 0 {
		printUsage()
		return 0
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]

	switch sub {
	case "version", "-v", "--version":
		fmt.Printf("gofastsh %s\n", version)
		return 0
	case "help", "-h", "--help":
		printUsage()
		return 0
	case "run":
		return cmdRun(ctx, rest)
	case "batch":
		return cmdBatch(ctx, rest)
	case "mcp":
		return cmdMCP(ctx, rest)
	case "doctor":
		return cmdDoctor(ctx, rest)
	case "ui":
		return cmdUI(ctx, rest)
	case "stats":
		return cmdStats(rest)
	case "install":
		return cmdInstall(rest, false)
	case "uninstall":
		return cmdInstall(rest, true)
	case "sandbox-revoke":
		return cmdSandboxRevoke(rest)
	default:
		fmt.Fprintf(os.Stderr, "gofastsh: unknown subcommand %q\n\n", args[0])
		printUsage()
		return 2
	}
}

func defaultMetricsPath() string {
	if os.Getenv("GOFASTSH_NO_METRICS") == "1" {
		return ""
	}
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

type lazyWebFetcher struct {
	once sync.Once
	f    *web.Fetcher
}

func (l *lazyWebFetcher) Fetch(ctx context.Context, opts types.FetchOptions) types.FetchResult {
	l.once.Do(func() {
		l.f = web.NewFetcher(defaultWebCacheDir())
	})
	return l.f.Fetch(ctx, opts)
}

func newStack() (*winproc.Runner, *shell.Engine, *metrics.Store) {
	runner := winproc.NewRunner()
	fetcher := &lazyWebFetcher{}
	filter := digest.NewFilter("")
	store := metrics.NewStore(defaultMetricsPath())
	eng := shell.NewEngine(runner, fetcher, filter, store)
	return runner, eng, store
}

func newOneShotStack() (*winproc.Runner, *shell.Engine, *metrics.Store) {
	runner := winproc.NewRunner()
	fetcher := &lazyWebFetcher{}
	filter := digest.NewFilter("")
	store := metrics.NewWriteOnlyStore(defaultMetricsPath())
	eng := shell.NewEngine(runner, fetcher, filter, store)
	eng.SetOneShot(true)
	return runner, eng, store
}

func newMCPStack() (*winproc.Runner, *shell.Engine, *metrics.Store) {
	runner := winproc.NewRunner()
	fetcher := &lazyWebFetcher{}
	filter := digest.NewFilter("")
	store := metrics.NewAsyncStore(defaultMetricsPath())
	eng := shell.NewEngine(runner, fetcher, filter, store)
	return runner, eng, store
}

func parseNoBuiltinEnv() map[string]bool {
	raw := strings.TrimSpace(os.Getenv("GOFASTSH_NO_BUILTIN"))
	if raw == "" {
		return nil
	}
	if raw == "1" || raw == "*" || strings.EqualFold(raw, "all") {
		return map[string]bool{"*": true}
	}
	out := make(map[string]bool)
	for _, part := range strings.Split(raw, ",") {
		p := strings.ToLower(strings.TrimSpace(part))
		if p != "" {
			out[p] = true
		}
	}
	return out
}

func cmdRun(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	cwd := fs.String("cwd", "", "working directory")
	root := fs.String("root", os.Getenv("GOFASTSH_ROOT"), "optional --root path fence")
	shellKind := fs.String("shell", "", "shell tier: auto, posix, powershell, gitbash")
	timeoutMs := fs.Int("timeout-ms", 30000, "command timeout in milliseconds")
	maxOut := fs.Int("max-output", 0, "output byte cap (0=16384 default, -1=unlimited)")
	fresh := fs.Bool("fresh", false, "bypass read cache")
	sandbox := fs.Bool("sandbox", os.Getenv("GOFASTSH_SANDBOX") == "1", "Win32 AppContainer kernel sandbox (offline by default)")
	sandboxNet := fs.Bool("sandbox-net", os.Getenv("GOFASTSH_SANDBOX_NET") == "1", "allow outbound internet inside AppContainer sandbox")
	fallbackEnc := fs.String("fallback-encoding", os.Getenv("GOFASTSH_FALLBACK_ENCODING"), "fallback encoding for non-UTF-8 output")
	quiet := fs.Bool("quiet", os.Getenv("GOFASTSH_QUIET") == "1", "suppress stderr timing footnote")
	quietShort := fs.Bool("q", false, "suppress stderr timing footnote")
	asJSON := fs.Bool("json", false, "emit structured JSON result")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: gofastsh run [flags] <command>")
		return 2
	}
	command := strings.Join(fs.Args(), " ")

	runner, eng, _ := newOneShotStack()
	defer eng.Close()
	defer runner.Close()

	opts := types.RunOptions{
		Cwd:             *cwd,
		Root:            *root,
		Timeout:         time.Duration(*timeoutMs) * time.Millisecond,
		MaxOutput:       *maxOut,
		Fresh:           *fresh,
		Sandbox:         *sandbox,
		SandboxAllowNet: *sandboxNet,
		ShellKind:       *shellKind,
		FallbackEnc:     *fallbackEnc,
		NoBuiltin:       parseNoBuiltinEnv(),
	}

	res := eng.Run(ctx, command, opts)
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(res); err != nil {
			fmt.Fprintf(os.Stderr, "gofastsh run: encode json: %v\n", err)
			return 1
		}
		return res.ExitCode
	}

	if res.Stdout != "" {
		_, _ = os.Stdout.WriteString(res.Stdout)
	}
	if res.Stderr != "" {
		_, _ = os.Stderr.WriteString(res.Stderr)
		if !strings.HasSuffix(res.Stderr, "\n") {
			_, _ = os.Stderr.WriteString("\n")
		}
	}
	if res.Error != "" && !strings.Contains(res.Stderr, res.Error) {
		fmt.Fprintf(os.Stderr, "gofastsh error: %s\n", res.Error)
	}
	if !*quiet && !*quietShort && isInteractiveStderr() {
		extra := ""
		if res.CacheHit {
			extra += " cache=hit"
		}
		if res.DetachedPipe {
			extra += fmt.Sprintf(" detached_pid=%d", res.DetachedPID)
		}
		if res.Truncated {
			extra += " truncated=true"
		}
		fmt.Fprintf(os.Stderr, "[gofastsh tier=%s exit=%d %.2fms%s]\n", res.Tier, res.ExitCode, res.DurationMs, extra)
	}
	return res.ExitCode
}

func cmdBatch(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("batch", flag.ContinueOnError)
	cwd := fs.String("cwd", "", "default working directory")
	root := fs.String("root", os.Getenv("GOFASTSH_ROOT"), "optional --root path fence")
	timeoutMs := fs.Int("timeout-ms", 30000, "per-command default timeout in ms")
	asJSON := fs.Bool("json", false, "emit structured JSON result")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: gofastsh batch [flags] <cmd1> <cmd2> ...")
		return 2
	}

	items := make([]types.BatchItem, 0, fs.NArg())
	for i, c := range fs.Args() {
		items = append(items, types.BatchItem{
			ID:        fmt.Sprintf("cmd-%d", i+1),
			Command:   c,
			TimeoutMs: *timeoutMs,
		})
	}

	runner, eng, _ := newOneShotStack()
	defer eng.Close()
	defer runner.Close()

	baseOpts := types.RunOptions{
		Cwd:         *cwd,
		Root:        *root,
		Timeout:     time.Duration(*timeoutMs) * time.Millisecond,
		FallbackEnc: os.Getenv("GOFASTSH_FALLBACK_ENCODING"),
		NoBuiltin:   parseNoBuiltinEnv(),
	}

	res := eng.RunBatch(ctx, items, baseOpts)
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(res); err != nil {
			fmt.Fprintf(os.Stderr, "gofastsh batch: encode json: %v\n", err)
			return 1
		}
	} else {
		for i, r := range res.Results {
			fmt.Printf("=== [%d] %s (exit=%d, tier=%s, %.2fms) ===\n", i+1, r.Command, r.ExitCode, r.Tier, r.DurationMs)
			if r.Stdout != "" {
				fmt.Print(r.Stdout)
				if !strings.HasSuffix(r.Stdout, "\n") {
					fmt.Println()
				}
			}
			if r.Stderr != "" {
				fmt.Fprintf(os.Stderr, "[stderr] %s", r.Stderr)
				if !strings.HasSuffix(r.Stderr, "\n") {
					fmt.Fprintln(os.Stderr)
				}
			} else if r.Error != "" {
				fmt.Fprintf(os.Stderr, "[error] %s\n", r.Error)
			}
		}
		fmt.Fprintf(os.Stderr, "[batch done: %d ok, %d failed, total %.2fms]\n", res.Succeeded, res.Failed, res.DurationMs)
	}
	if res.Failed > 0 {
		return 1
	}
	return 0
}

func cmdMCP(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	root := fs.String("root", os.Getenv("GOFASTSH_ROOT"), "optional --root path fence")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	runner, eng, store := newMCPStack()
	defer func() {
		if cerr := store.Close(); cerr != nil {
			fmt.Fprintf(os.Stderr, "gofastsh mcp: flush metrics: %v\n", cerr)
		}
	}()
	defer eng.Close()
	defer runner.Close()

	srv := mcp.NewServer(eng, runner, *root)
	if err := srv.ServeStdio(ctx, os.Stdin, os.Stdout); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(os.Stderr, "gofastsh mcp error: %v\n", err)
		return 1
	}
	return 0
}

func cmdDoctor(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "emit JSON report")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	runner, eng, _ := newStack()
	defer eng.Close()
	defer runner.Close()

	report := doctor.Run(ctx, eng, runner)
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			fmt.Fprintf(os.Stderr, "gofastsh doctor: encode json: %v\n", err)
			return 1
		}
	} else {
		fmt.Print(doctor.FormatReport(report))
		if winproc.AppContainerAvailable() {
			sid, _ := winproc.AppContainerSIDString()
			fmt.Printf("AppContainer Kernel Sandbox: AVAILABLE (profile=%s, sid=%s)\n", winproc.AppContainerProfileName, sid)
		} else {
			fmt.Println("AppContainer Kernel Sandbox: unavailable (will fall back to restricted Job+Env)")
		}
	}

	for _, c := range report.Checks {
		if !c.Passed {
			return 1
		}
	}
	return 0
}

func cmdUI(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("ui", flag.ContinueOnError)
	addr := fs.String("addr", "127.0.0.1:17890", "loopback listen address (127.0.0.1 only)")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	runner, eng, store := newStack()
	defer eng.Close()
	defer runner.Close()

	srv := ui.NewServer(store, runner)
	bound, token, err := srv.Start(ctx, *addr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gofastsh ui error: %v\n", err)
		return 1
	}
	defer srv.Close()

	fmt.Printf("gofastsh dashboard listening on http://%s\n", bound)
	fmt.Printf("Session CSRF token (X-GoFastsh-Token): %s\n", token)
	fmt.Println("Press Ctrl+C to stop.")
	<-ctx.Done()
	return 0
}

func cmdStats(args []string) int {
	fs := flag.NewFlagSet("stats", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "emit JSON stats")
	limit := fs.Int("recent", 15, "number of recent events")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	store := metrics.NewStore(defaultMetricsPath())
	summary := store.Summary(*limit)
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(summary); err != nil {
			fmt.Fprintf(os.Stderr, "gofastsh stats: encode json: %v\n", err)
			return 1
		}
		return 0
	}

	fmt.Printf("gofastsh Local Metrics (%s)\n", defaultMetricsPath())
	fmt.Printf("  Total commands:     %d\n", summary.TotalCommands)
	fmt.Printf("  Cache hits:         %d\n", summary.CacheHits)
	fmt.Printf("  Fallbacks:          %d\n", summary.Fallbacks)
	fmt.Printf("  Detached stalls:    %d\n", summary.DetachedStalls)
	fmt.Printf("  Bytes saved:        %d\n", summary.TotalBytesSaved)
	fmt.Printf("  Avg duration:       %.2f ms\n", summary.AvgDurationMs)
	fmt.Printf("  Est. time saved:    %.2f s\n", summary.EstTimeSavedSec)
	if len(summary.TierCounts) > 0 {
		fmt.Println("  Tier breakdown:")
		for k, v := range summary.TierCounts {
			fmt.Printf("    %-16s %d\n", k, v)
		}
	}
	return 0
}

func cmdInstall(args []string, uninstallMode bool) int {
	name := "install"
	if uninstallMode {
		name = "uninstall"
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	only := fs.String("only", "", "comma-separated clients (antigravity,claude-code,cursor,codex,opencode,opencode-v1)")
	dryRun := fs.Bool("dry-run", false, "preview changes without modifying files")
	withSkill := fs.Bool("with-skill", false, "also install the optional non-intrusive OpenCode Agent Skill (~/.config/opencode/skills/gofastsh/SKILL.md)")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	var targets []string
	if strings.TrimSpace(*only) != "" {
		for _, p := range strings.Split(*only, ",") {
			if t := strings.TrimSpace(p); t != "" {
				targets = append(targets, t)
			}
		}
	}

	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "gofastsh %s: resolve home dir: %v\n", name, err)
		return 1
	}

	var actions []install.Action
	if uninstallMode {
		actions, err = install.Uninstall(targets, home, *dryRun)
	} else {
		exe, exeErr := os.Executable()
		if exeErr != nil {
			fmt.Fprintf(os.Stderr, "gofastsh install: resolve executable: %v\n", exeErr)
			return 1
		}
		exe, _ = filepath.Abs(exe)
		actions, err = install.Install(exe, targets, home, *dryRun)
		if err == nil && *withSkill {
			for _, a := range actions {
				if a.Client == "opencode" || a.Client == "opencode-v1" {
					skillAct, serr := install.InstallOpenCodeSkill(home, *dryRun)
					if serr != nil {
						err = fmt.Errorf("install opencode skill: %w", serr)
					} else {
						actions = append(actions, skillAct)
					}
					break
				}
			}
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "gofastsh %s error: %v\n", name, err)
		return 1
	}

	modeLabel := "APPLIED"
	if *dryRun {
		modeLabel = "DRY-RUN"
	}
	fmt.Printf("gofastsh %s (%s):\n", name, modeLabel)
	for _, a := range actions {
		line := fmt.Sprintf("  %-14s | %-18s | %s", a.Client, a.Status, a.ConfigPath)
		if a.BackupPath != "" {
			line += fmt.Sprintf(" (backup: %s)", a.BackupPath)
		}
		fmt.Println(line)
	}
	return 0
}

func cmdSandboxRevoke(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: gofastsh sandbox-revoke <dir>")
		return 2
	}
	dir := args[0]
	if err := winproc.RevokeWorkspaceACL(dir); err != nil {
		fmt.Fprintf(os.Stderr, "gofastsh sandbox-revoke: %v\n", err)
		return 1
	}
	fmt.Printf("Revoked AppContainer (%s) ACL from %s\n", winproc.AppContainerProfileName, dir)
	return 0
}

func isInteractiveStderr() bool {
	fi, err := os.Stderr.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}

func printUsage() {
	fmt.Print(`gofastsh — Fast, stable Go Windows command runner, POSIX engine, web distiller & MCP server

Usage:
  gofastsh run [flags] <command>        Run a command via Tier-0 POSIX/builtins or warm shell
  gofastsh batch [flags] <c1> <c2> ...  Run commands concurrently in one batch
  gofastsh mcp [--root DIR]             Start 3-tool stdio JSON-RPC 2.0 MCP server
  gofastsh doctor [--json]              Benchmark & verify POSIX, cache, GBK, pipe-stall recovery
  gofastsh ui [--addr 127.0.0.1:17890]  Launch local honest observability dashboard
  gofastsh stats [--json]               Print local runtime metrics summary
  gofastsh install [--only ...] [--with-skill] [--dry-run]   Safely wire MCP config (no punitive deny hooks)
  gofastsh uninstall [--only ...] [--dry-run]                Cleanly remove gofastsh MCP entries & skill
  gofastsh sandbox-revoke <dir>                              Revoke AppContainer sandbox ACL from a workspace dir
  gofastsh version                                           Print version

Supported --only clients: antigravity, claude-code, cursor, codex, opencode (native V2 mcp.servers), opencode-v1 (legacy flat mcp)

Transparent Shell Shim (for Claude Code / OpenCode / Codex / custom bash paths):
  Build fastsh-sh.exe and set CLAUDE_CODE_GIT_BASH_PATH=...\fastsh-sh.exe
  or OPENCODE_GIT_BASH_PATH=...\fastsh-sh.exe (interactive TTY sessions auto-delegate to Git Bash)
`)
}
