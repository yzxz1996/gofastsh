package shim

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	osexec "os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"gofastsh/internal/fence"
	"gofastsh/internal/types"
	"gofastsh/internal/winproc"
	"mvdan.cc/sh/v3/syntax"
)

const defaultShimTimeout = 10 * time.Minute

type bashASTPrechecker interface {
	ShouldDelegateToGitBash(script, scriptName string) bool
}

type trackingWriter struct {
	w     io.Writer
	wrote atomic.Bool
}

func (tw *trackingWriter) Write(p []byte) (int, error) {
	if len(p) > 0 {
		tw.wrote.Store(true)
	}
	return tw.w.Write(p)
}

// Execute runs a transparent POSIX/Bash shell invocation through gofastsh's
// ShellExecutor (or delegates to Git Bash when GOFASTSH_SHIM_PASSTHROUGH=1).
// Stdout and stderr are written verbatim with zero banners or truncation.
func Execute(
	ctx context.Context,
	args []string,
	stdin io.Reader,
	stdout, stderr io.Writer,
	exec types.ShellExecutor,
	runner types.ProcessRunner,
) int {
	if ctx == nil {
		ctx = context.Background()
	}
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}

	opts := buildRunOptionsFromEnv()

	// Escape hatch: delegate verbatim to real Git Bash when requested.
	if isEnvTrue("GOFASTSH_SHIM_PASSTHROUGH") {
		return executePassthrough(ctx, args, stdin, stdout, stderr, runner, opts)
	}

	inv, err := ParseBashArgs(args)
	if err != nil {
		// Fail-closed compatibility: if the caller passed an exotic GNU Bash CLI option
		// and neither --root nor --sandbox is active, delegate verbatim to real Git Bash.
		if errors.Is(err, errInvalidOption) && opts.Root == "" && !opts.Sandbox && canDelegateToGitBash() {
			return executePassthrough(ctx, args, stdin, stdout, stderr, runner, opts)
		}
		_, _ = fmt.Fprintf(stderr, "%s\n", err.Error())
		return parseErrorExitCode(err)
	}

	if inv.PrintVersion {
		_, _ = io.WriteString(stdout, VersionString+"\n")
		return 0
	}

	if inv.PrintHelp {
		_, _ = io.WriteString(stdout, helpText())
		return 0
	}

	// Enforce --root containment on script file paths when GOFASTSH_ROOT is set.
	if inv.ScriptFile != "" && opts.Root != "" {
		f, ferr := fence.New(opts.Root)
		if ferr != nil {
			_, _ = fmt.Fprintf(stderr, "fastsh-sh: %v\n", ferr)
			return 1
		}
		if _, rerr := f.ResolvePath("", inv.ScriptFile); rerr != nil {
			_, _ = fmt.Fprintf(stderr, "fastsh-sh: %s: %v\n", inv.ScriptName, rerr)
			return 1
		}
	}

	rawScript := inv.Command
	if inv.FromStdin {
		if stdin == nil {
			return 0
		}
		if !inv.explicitS && isInteractiveReader(stdin) {
			return executeInteractivePassthrough(ctx, args, stdin, stdout, stderr)
		}
		raw, rerr := io.ReadAll(io.LimitReader(stdin, maxScriptBytes+1))
		if rerr != nil {
			_, _ = fmt.Fprintf(stderr, "fastsh-sh: read stdin: %v\n", rerr)
			return 1
		}
		if len(raw) > maxScriptBytes {
			_, _ = fmt.Fprintf(stderr, "fastsh-sh: stdin: %v\n", errScriptTooBig)
			return 1
		}
		rawScript = normalizeScriptText(raw)
	}

	if strings.TrimSpace(rawScript) == "" {
		return 0
	}

	if exec == nil {
		_, _ = io.WriteString(stderr, "fastsh-sh: shell executor not configured\n")
		return 1
	}

	script := BuildScript(inv, rawScript)
	scriptName := inv.ScriptName
	if scriptName == "" {
		scriptName = "/usr/bin/bash"
	}

	// Fail-closed AST compatibility gate: delegate verbatim to real Git Bash when a script
	// uses GNU Bash constructs outside mvdan/sh's faithful subset (process substitution <(...),
	// coproc, extglob, interactive job control, login profile sourcing, etc.), provided no
	// --root fence or --sandbox policy is active. Check AST BEFORE probing Git Bash on disk
	// so normal scripts avoid DetectGitBash/os.Executable overhead entirely.
	if opts.Root == "" && !opts.Sandbox {
		var delegate bool
		if pre, ok := exec.(bashASTPrechecker); ok {
			// Single-pass parse: populates Engine's AST cache so exec.Run reuses the AST.
			delegate = pre.ShouldDelegateToGitBash(script, scriptName)
		} else {
			delegate = shouldDelegateToGitBash(script)
		}
		if delegate && canDelegateToGitBash() {
			if inv.FromStdin {
				return executePassthrough(ctx, args, strings.NewReader(rawScript), stdout, stderr, runner, opts)
			}
			return executePassthrough(ctx, args, stdin, stdout, stderr, runner, opts)
		}
	}

	opts.ScriptName = scriptName
	opts.ScriptFile = inv.ScriptFile
	if !inv.FromStdin && stdin != nil && !isInteractiveReader(stdin) {
		opts.Stdin = stdin
	}
	errTracker := &trackingWriter{w: stderr}
	opts.Stdout = stdout
	opts.Stderr = errTracker

	res := exec.Run(ctx, script, opts)

	// Only write res.Stdout/res.Stderr if the executor did not already stream directly to opts.Stdout/opts.Stderr
	// (for example, test doubles that return RunResult strings without writing to opts.Stdout/Stderr).
	if res.Stdout != "" {
		_, _ = io.WriteString(stdout, res.Stdout)
	}
	if res.Stderr != "" {
		_, _ = io.WriteString(stderr, res.Stderr)
	} else if res.ExitCode != 0 && res.Error != "" && !res.TimedOut && !errTracker.wrote.Load() {
		_, _ = fmt.Fprintf(stderr, "%s\n", res.Error)
	}

	return res.ExitCode
}

func canDelegateToGitBash() bool {
	bashPath := winproc.DetectGitBash()
	if bashPath == "" {
		return false
	}
	if selfExe, err := os.Executable(); err == nil && sameExecutablePath(selfExe, bashPath) {
		return false
	}
	return true
}

// shouldDelegateToGitBash performs a sub-0.1ms AST pre-flight check to detect GNU Bash
// constructs that mvdan.cc/sh/v3 does not emulate identically on Windows, so fastsh-sh
// fails closed to real Git Bash instead of producing wrong output or errors.
func shouldDelegateToGitBash(script string) bool {
	parser := syntax.NewParser(syntax.Variant(syntax.LangBash))
	prog, err := parser.Parse(strings.NewReader(script), "")
	if err != nil {
		// Unparseable or bleeding-edge Bash syntax -> let real Git Bash execute or report exact error.
		return true
	}

	delegate := false
	syntax.Walk(prog, func(node syntax.Node) bool {
		if delegate || node == nil {
			return false
		}
		switch n := node.(type) {
		case *syntax.ProcSubst:
			// <(cmd) and >(cmd) process substitution are unsupported on Windows in mvdan/sh.
			delegate = true
			return false
		case *syntax.CoprocClause:
			delegate = true
			return false
		case *syntax.ExtGlob:
			delegate = true
			return false
		case *syntax.CallExpr:
			if len(n.Args) == 0 {
				return true
			}
			lit := n.Args[0].Lit()
			switch lit {
			case "jobs", "fg", "bg", "disown", "compgen", "complete", "compopt",
				"bind", "history", "fc", "enable", "builtin", "ulimit", "umask",
				"caller", "mapfile", "readarray":
				delegate = true
				return false
			case "source", ".":
				if len(n.Args) >= 2 {
					arg := strings.ToLower(wordText(n.Args[1]))
					if strings.Contains(arg, "bashrc") ||
						strings.Contains(arg, "bash_profile") ||
						strings.Contains(arg, "/etc/profile") ||
						strings.Contains(arg, "nvm") ||
						strings.Contains(arg, "conda") ||
						strings.Contains(arg, "activate") {
						delegate = true
						return false
					}
				}
			}
		}
		return true
	})
	return delegate
}

func wordText(w *syntax.Word) string {
	if w == nil {
		return ""
	}
	var b strings.Builder
	for _, p := range w.Parts {
		switch v := p.(type) {
		case *syntax.Lit:
			b.WriteString(v.Value)
		case *syntax.SglQuoted:
			b.WriteString(v.Value)
		case *syntax.DblQuoted:
			for _, dp := range v.Parts {
				if l, ok := dp.(*syntax.Lit); ok {
					b.WriteString(l.Value)
				}
			}
		}
	}
	return b.String()
}

// executeInteractivePassthrough transparently delegates interactive TTY shell sessions
// (e.g. OpenCode's embedded terminal when "shell" or OPENCODE_GIT_BASH_PATH points to
// fastsh-sh.exe) directly to real Git Bash with stdio attached verbatim.
func executeInteractivePassthrough(
	ctx context.Context,
	args []string,
	stdin io.Reader,
	stdout, stderr io.Writer,
) int {
	bashPath := winproc.DetectGitBash()
	if bashPath == "" {
		return 0
	}
	if selfExe, err := os.Executable(); err == nil && sameExecutablePath(selfExe, bashPath) {
		return 0
	}

	cmd := osexec.CommandContext(ctx, bashPath, args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	if err == nil {
		return 0
	}
	var exitErr *osexec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	_, _ = fmt.Fprintf(stderr, "fastsh-sh: interactive passthrough %s: %v\n", bashPath, err)
	return 1
}

func executePassthrough(
	ctx context.Context,
	args []string,
	stdin io.Reader,
	stdout, stderr io.Writer,
	runner types.ProcessRunner,
	opts types.RunOptions,
) int {
	bashPath := winproc.DetectGitBash()
	if bashPath == "" {
		_, _ = io.WriteString(stderr, "fastsh-sh: GOFASTSH_SHIM_PASSTHROUGH=1 is set, but Git Bash was not found\n")
		return 127
	}

	if selfExe, err := os.Executable(); err == nil && sameExecutablePath(selfExe, bashPath) {
		_, _ = io.WriteString(stderr, "fastsh-sh: GOFASTSH_SHIM_PASSTHROUGH=1 resolved to fastsh-sh itself\n")
		return 126
	}

	if runner != nil {
		passOpts := opts
		if stdin != nil && !isInteractiveReader(stdin) {
			passOpts.Stdin = stdin
		}
		passOpts.Stdout = stdout
		passOpts.Stderr = stderr
		res := runner.ExecExternal(ctx, bashPath, args, passOpts)
		if res.Stdout != "" {
			_, _ = io.WriteString(stdout, res.Stdout)
		}
		if res.Stderr != "" {
			_, _ = io.WriteString(stderr, res.Stderr)
		} else if res.ExitCode != 0 && res.Error != "" {
			_, _ = fmt.Fprintf(stderr, "%s\n", res.Error)
		}
		return res.ExitCode
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if opts.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}

	cmd := osexec.CommandContext(runCtx, bashPath, args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if opts.Cwd != "" {
		cmd.Dir = opts.Cwd
	}

	err := cmd.Run()
	if err == nil {
		return 0
	}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return 124
	}
	var exitErr *osexec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	_, _ = fmt.Fprintf(stderr, "fastsh-sh: passthrough %s: %v\n", bashPath, err)
	return 1
}

func buildRunOptionsFromEnv() types.RunOptions {
	root := strings.TrimSpace(os.Getenv("GOFASTSH_ROOT"))
	cwd := ""
	if root != "" {
		// Preserve caller's process working directory when it is already inside
		// GOFASTSH_ROOT; otherwise let Engine/fence anchor Cwd to GOFASTSH_ROOT.
		if wd, err := os.Getwd(); err == nil && wd != "" {
			if f, ferr := fence.New(root); ferr == nil {
				if resolvedWd, rerr := f.ResolvePath("", wd); rerr == nil {
					cwd = resolvedWd
				}
			}
		}
	}

	timeout := defaultShimTimeout
	if rawMs := strings.TrimSpace(os.Getenv("GOFASTSH_TIMEOUT_MS")); rawMs != "" {
		if ms, err := strconv.Atoi(rawMs); err == nil && ms > 0 {
			timeout = time.Duration(ms) * time.Millisecond
		}
	}

	return types.RunOptions{
		Cwd:             cwd,
		Root:            root,
		Timeout:         timeout,
		MaxOutput:       -1, // Unlimited: transparent shim must never truncate or inject banners.
		FallbackEnc:     strings.TrimSpace(os.Getenv("GOFASTSH_FALLBACK_ENCODING")),
		NoBuiltin:       parseNoBuiltinEnv(),
		Sandbox:         isEnvTrue("GOFASTSH_SANDBOX"),
		SandboxAllowNet: isEnvTrue("GOFASTSH_SANDBOX_NET"),
	}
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
	if len(out) == 0 {
		return nil
	}
	return out
}

func isEnvTrue(key string) bool {
	v := strings.TrimSpace(os.Getenv(key))
	return v == "1" || strings.EqualFold(v, "true")
}

func parseErrorExitCode(err error) int {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return 127
	case errors.Is(err, os.ErrPermission), errors.Is(err, errScriptIsDir):
		return 126
	case errors.Is(err, errScriptTooBig):
		return 1
	default:
		return 2
	}
}

func isInteractiveReader(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}

func sameExecutablePath(a, b string) bool {
	ca, errA := filepath.Abs(a)
	if errA != nil {
		ca = filepath.Clean(a)
	}
	cb, errB := filepath.Abs(b)
	if errB != nil {
		cb = filepath.Clean(b)
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func helpText() string {
	return VersionString + `
Usage: fastsh-sh [options] [-c command_string [command_name [argument ...]]]
       fastsh-sh [options] [script_file [argument ...]]
       fastsh-sh [options] -s [argument ...]

Transparent POSIX/Bash drop-in shell shim powered by gofastsh.

Options:
  -c <cmd>         Execute command_string
  -s               Read commands from standard input
  -e               Exit immediately on command failure (errexit)
  -u               Treat unset variables as errors (nounset)
  -x               Print commands before executing (xtrace)
  -o <opt>         Set shell option (pipefail, errexit, nounset, allexport, ...)
  +o <opt>         Unset shell option
  -l, --login      Accepted for login-shell compatibility
  --noprofile      Accepted for Bash compatibility
  --norc           Accepted for Bash compatibility
  --version        Print Bash-compatible version string and exit
  --help           Print this help message and exit

Environment Variables:
  GOFASTSH_ROOT               Optional root directory path fence
  GOFASTSH_SANDBOX            Set to 1/true to enable AppContainer / Job sandbox
  GOFASTSH_SANDBOX_NET        Set to 1/true to allow network inside AppContainer
  GOFASTSH_TIMEOUT_MS         Command timeout in milliseconds (default: 600000)
  GOFASTSH_FALLBACK_ENCODING  Non-UTF-8 fallback encoding (e.g. gbk, cp936, none)
  GOFASTSH_NO_BUILTIN         Bypass Tier-0 builtins ("*" or comma-separated names)
  GOFASTSH_SHIM_PASSTHROUGH   Set to 1/true to delegate directly to Git Bash
`
}
