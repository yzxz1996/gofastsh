package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/interp"
	"mvdan.cc/sh/v3/syntax"

	"gofastsh/internal/cache"
	"gofastsh/internal/fence"
	"gofastsh/internal/types"
	"gofastsh/internal/winproc"
)

const (
	defaultRunTimeout = 30 * time.Second
	defaultMaxOutput  = 16384
	maxASTCacheSize   = 512
	maxCwdCacheSize   = 128
	maxFenceCacheSize = 64
)

// Compile-time check that *Engine implements types.ShellExecutor.
var _ types.ShellExecutor = (*Engine)(nil)

var unrestrictedFence = &fence.Fence{}

type astKey struct {
	scriptName string
	command    string
}

type cachedProgram struct {
	prog          *syntax.File
	hasBackground bool
	needsGitBash  bool
}

type cachedCwd struct {
	native     string
	normNative string
	posix      string
	epoch      uint64
}

type envSnapshot struct {
	env     *fastEnviron
	baseMap map[string]string
}

type runSlot struct {
	f       *fence.Fence
	effOpts types.RunOptions
	baseEnv map[string]string
	state   *execState
}

type pooledRunner struct {
	r         *interp.Runner
	slot      *runSlot
	stdoutBuf syncBuffer
	stderrBuf syncBuffer
	state     execState
}

// Engine executes POSIX shell scripts via mvdan.cc/sh/v3 with fail-closed
// Tier-0 built-ins, a write-barrier-aware WorkspaceCache, optional --root
// path fencing, and external / warm-shell delegation through ProcessRunner.
type Engine struct {
	runner  types.ProcessRunner
	fetcher types.WebFetcher
	filter  types.OutputFilter
	metrics types.MetricsRecorder
	cache   *cache.WorkspaceCache

	oneShot atomic.Bool

	envMu          sync.RWMutex
	baseEnvSnap    *envSnapshot
	sandboxEnvSnap *envSnapshot

	runnerPool sync.Pool // *pooledRunner
	parserPool sync.Pool // *syntax.Parser

	astMu    sync.RWMutex
	astCache map[astKey]*cachedProgram

	cwdMu    sync.RWMutex
	cwdCache map[string]cachedCwd

	fenceMu    sync.RWMutex
	fenceCache map[string]*fence.Fence
}

// NewEngine creates a new ShellExecutor Engine.
// fetcher, filter, and metrics may be nil and are handled gracefully.
func NewEngine(
	runner types.ProcessRunner,
	fetcher types.WebFetcher,
	filter types.OutputFilter,
	metrics types.MetricsRecorder,
) *Engine {
	e := &Engine{
		runner:     runner,
		fetcher:    fetcher,
		filter:     filter,
		metrics:    metrics,
		cache:      cache.NewWorkspaceCache(0),
		astCache:   make(map[astKey]*cachedProgram, 32),
		cwdCache:   make(map[string]cachedCwd, 8),
		fenceCache: make(map[string]*fence.Fence, 4),
	}
	e.parserPool.New = func() any {
		return syntax.NewParser(syntax.Variant(syntax.LangBash))
	}
	return e
}

// SetOneShot configures the engine for single-shot CLI invocations (such as fastsh-sh.exe).
// Enabling one-shot mode disables Runner pooling and irreversibly disables background
// ReadDirectoryChangesW directory watchers on this Engine's cache to avoid kernel handle
// creation and teardown overhead on short-lived processes.
func (e *Engine) SetOneShot(enabled bool) {
	e.oneShot.Store(enabled)
	if enabled {
		e.cache.DisableWatchers()
	}
}

// Cache exposes the engine's underlying WorkspaceCache.
func (e *Engine) Cache() *cache.WorkspaceCache {
	return e.cache
}

// InvalidateAll clears the workspace read cache and cached engine metadata and bumps its write epoch.
func (e *Engine) InvalidateAll() {
	e.cache.InvalidateAll()
	e.envMu.Lock()
	e.baseEnvSnap = nil
	e.sandboxEnvSnap = nil
	e.envMu.Unlock()
	e.cwdMu.Lock()
	clear(e.cwdCache)
	e.cwdMu.Unlock()
	e.fenceMu.Lock()
	clear(e.fenceCache)
	e.fenceMu.Unlock()
}

// ShouldDelegateToGitBash parses script once (populating the engine AST cache so the
// subsequent Run reuses the exact same AST without reparsing) and reports whether the
// script uses GNU Bash constructs outside mvdan/sh's faithful subset on Windows.
func (e *Engine) ShouldDelegateToGitBash(script, scriptName string) bool {
	if strings.TrimSpace(script) == "" {
		return false
	}
	scriptName = strings.TrimSpace(scriptName)
	if scriptName == "" {
		scriptName = "/usr/bin/bash"
	}
	cp, err := e.getOrParseProgram(script, scriptName)
	if err != nil {
		// Unparseable or bleeding-edge Bash syntax -> let real Git Bash execute or report exact error.
		return true
	}
	return cp.needsGitBash
}

// Stats returns live workspace cache statistics.
func (e *Engine) Stats() map[string]any {
	return e.cache.Stats()
}

// Close releases background directory watchers and resources cleanly.
func (e *Engine) Close() error {
	return e.cache.Close()
}

// Run executes command under opts across Tier-0 POSIX/built-in, Tier-1 warm
// shell, or Tier-2 external process tiers.
func (e *Engine) Run(ctx context.Context, command string, opts types.RunOptions) types.RunResult {
	start := time.Now()
	res := types.RunResult{
		Command: command,
		Tier:    "tier0_posix",
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultRunTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	f, err := e.getFence(opts.Root)
	if err != nil {
		return e.finishResult(res, 1, "", err.Error()+"\n", err.Error(), "", start, opts, false)
	}

	cwd, posixCwd, err := e.resolveCwdFast(f, opts.Cwd)
	if err != nil {
		return e.finishResult(res, 1, "", err.Error()+"\n", err.Error(), "", start, opts, false)
	}

	effOpts := opts
	effOpts.Cwd = cwd
	effOpts.Timeout = timeout

	shellKind := strings.ToLower(strings.TrimSpace(opts.ShellKind))
	if shellKind == "powershell" || shellKind == "gitbash" {
		if e.runner == nil {
			msg := fmt.Sprintf("process runner not configured for shell %q", shellKind)
			return e.finishResult(res, 1, "", msg+"\n", msg, shellKind, start, effOpts, false)
		}
		warmRes := e.runner.ExecWarmShell(runCtx, shellKind, command, effOpts)
		// Synchronously invalidate cache under workspace after warm shell execution.
		e.bumpBarrierFor(cwd, f)
		warmRes.Command = command
		if warmRes.Tier == "" {
			warmRes.Tier = "tier1_warm"
		}
		if warmRes.DurationMs <= 0 {
			warmRes.DurationMs = elapsedMs(start)
		}
		return e.postProcessResult(warmRes, shellKind, effOpts)
	}

	if strings.TrimSpace(command) == "" {
		res.DurationMs = elapsedMs(start)
		return e.postProcessResult(res, "", effOpts)
	}

	scriptName := strings.TrimSpace(opts.ScriptName)
	if scriptName == "" {
		scriptName = "/usr/bin/bash"
	}
	cp, err := e.getOrParseProgram(command, scriptName)
	if err != nil {
		return e.finishResult(res, 2, "", err.Error()+"\n", err.Error(), "parse", start, effOpts, false)
	}

	bashEnv, baseEnvMap := e.getBashEnviron(effOpts.Env, effOpts.Sandbox)

	pr, err := e.acquireRunner(cwd, bashEnv)
	if err != nil {
		return e.finishResult(res, 1, "", err.Error()+"\n", err.Error(), "", start, effOpts, false)
	}

	state := &pr.state
	state.reset()
	pr.stdoutBuf.resetForPool()
	pr.stderrBuf.resetForPool()

	streamOut := opts.Stdout != nil && e.filter == nil && opts.MaxOutput < 0
	streamErr := opts.Stderr != nil && e.filter == nil && opts.MaxOutput < 0

	var outSink io.Writer = &pr.stdoutBuf
	if streamOut {
		outSink = &syncWriter{w: opts.Stdout}
	}
	var errSink io.Writer = &pr.stderrBuf
	if streamErr {
		errSink = &syncWriter{w: opts.Stderr}
	}

	slot := pr.slot
	slot.f = f
	slot.effOpts = effOpts
	slot.baseEnv = baseEnvMap

	r := pr.r
	r.Env = bashEnv
	r.Reset()
	if err := interp.StdIO(opts.Stdin, outSink, errSink)(r); err != nil {
		e.releaseRunner(pr, false)
		return e.finishResult(res, 1, "", err.Error()+"\n", err.Error(), "", start, effOpts, false)
	}

	// Switch mvdan/sh into target directory directly (zero handlerCtx / os.Stat syscalls;
	// cwd was already verified above). On Windows, virtual POSIX mode matches Git Bash.
	if runtime.GOOS == "windows" && strings.HasPrefix(posixCwd, "/") {
		r.SetDirFast(posixCwd)
	} else {
		r.SetDirFast(cwd)
	}
	if opts.ScriptFile != "" {
		srcName := scriptName
		if srcName == "" || srcName == "/usr/bin/bash" {
			srcName = fence.ToPOSIXPath(opts.ScriptFile)
		}
		r.SetBashSource(srcName)
	} else {
		r.SetBashSource("")
	}

	runErr := r.Run(runCtx, cp.prog)

	// Synchronously bump write barriers for any directories written via redirections.
	for _, dir := range state.snapshotWroteDirs() {
		e.cache.BumpWriteBarrier(dir)
	}

	exitCode := 0
	var errMsg string
	timedOut := state.isTimedOut()

	if runErr != nil {
		var exitErr *interp.ExitError
		var exitStatus interp.ExitStatus
		switch {
		case errors.As(runErr, &exitErr):
			exitCode = exitErr.Status()
		case errors.As(runErr, &exitStatus):
			exitCode = int(exitStatus)
		case errors.Is(runErr, context.DeadlineExceeded) || errors.Is(runCtx.Err(), context.DeadlineExceeded):
			exitCode = 124
			timedOut = true
			errMsg = "command timed out"
			if !streamErr && pr.stderrBuf.Len() == 0 {
				_, _ = pr.stderrBuf.WriteString("command timed out\n")
			} else if streamErr {
				_, _ = io.WriteString(errSink, "command timed out\n")
			}
		case errors.Is(runErr, context.Canceled) || errors.Is(runCtx.Err(), context.Canceled):
			exitCode = 130
			errMsg = context.Canceled.Error()
		default:
			exitCode = 1
			errMsg = runErr.Error()
			if !streamErr && pr.stderrBuf.Len() == 0 {
				_, _ = pr.stderrBuf.WriteString(errMsg + "\n")
			} else if streamErr {
				_, _ = io.WriteString(errSink, errMsg+"\n")
			}
		}
	}

	tier := "tier0_posix"
	if state.usedExternal() {
		tier = "tier2_exec"
	} else if state.usedBuiltin() {
		tier = "tier0_builtin"
	}

	stdoutStr := pr.stdoutBuf.String()
	stderrStr := pr.stderrBuf.String()
	verb := state.verb()
	cacheHit := state.hasCacheHit()
	fallback := state.hasFallback()
	detPipe := state.detachedPipe()
	detPID := state.detachedPID()
	encFallback := state.encodingFallback()

	// Only return the pooled Runner if no static or dynamic background jobs (including
	// eval/source/trap `&` and process substitutions) or cancelled ctx can still touch it.
	canReuse := !cp.hasBackground && !r.HasActiveBackground() && !detPipe && runCtx.Err() == nil && !e.oneShot.Load()
	e.releaseRunner(pr, canReuse)

	res = types.RunResult{
		Command:          command,
		ExitCode:         exitCode,
		Stdout:           stdoutStr,
		Stderr:           stderrStr,
		DurationMs:       elapsedMs(start),
		Tier:             tier,
		CacheHit:         cacheHit,
		Fallback:         fallback,
		DetachedPipe:     detPipe,
		DetachedPID:      detPID,
		EncodingFallback: encFallback,
		TimedOut:         timedOut,
		Error:            errMsg,
	}

	return e.postProcessResult(res, verb, effOpts)
}

func (e *Engine) getFence(root string) (*fence.Fence, error) {
	root = strings.TrimSpace(root)
	if root == "" {
		return unrestrictedFence, nil
	}
	e.fenceMu.RLock()
	if f, ok := e.fenceCache[root]; ok {
		e.fenceMu.RUnlock()
		return f, nil
	}
	e.fenceMu.RUnlock()

	f, err := fence.New(root)
	if err != nil {
		return nil, err
	}
	e.fenceMu.Lock()
	if len(e.fenceCache) >= maxFenceCacheSize {
		clear(e.fenceCache)
	}
	e.fenceCache[root] = f
	e.fenceMu.Unlock()
	return f, nil
}

func (e *Engine) resolveCwdFast(f *fence.Fence, rawCwd string) (string, string, error) {
	// Only cache absolute cwd inputs (or "" resolved via live os.Getwd); relative paths
	// depend on the current process working directory and must not be cached across os.Chdir.
	var cacheKey string
	if !f.Enabled() && !e.oneShot.Load() {
		if rawCwd == "" {
			if wd, err := os.Getwd(); err == nil {
				cacheKey = wd
			}
		} else if filepath.IsAbs(fence.NormalizePOSIXPath(rawCwd)) {
			cacheKey = rawCwd
		}
		if cacheKey != "" {
			e.cwdMu.RLock()
			ent, ok := e.cwdCache[cacheKey]
			e.cwdMu.RUnlock()
			if ok && e.cache.Epoch() == ent.epoch && e.cache.IsNormWatched(ent.normNative) {
				return ent.native, ent.posix, nil
			}
		}
	}

	cwd, err := f.ResolveCwd(rawCwd)
	if err != nil {
		return "", "", err
	}
	info, serr := os.Stat(cwd)
	if serr != nil {
		return "", "", serr
	}
	if !info.IsDir() {
		return "", "", fmt.Errorf("cwd %q is not a directory", cwd)
	}

	if !e.oneShot.Load() {
		if f.Enabled() {
			_ = e.cache.WatchDir(f.Root())
		} else {
			_ = e.cache.WatchDir(cwd)
		}
	}

	posixCwd := cwd
	if runtime.GOOS == "windows" {
		posixCwd = fence.ToPOSIXPath(cwd)
	}

	if !f.Enabled() && !e.oneShot.Load() && cacheKey != "" {
		e.cwdMu.Lock()
		if len(e.cwdCache) >= maxCwdCacheSize {
			clear(e.cwdCache)
		}
		e.cwdCache[cacheKey] = cachedCwd{
			native:     cwd,
			normNative: cache.NormalizePathKey(cwd),
			posix:      posixCwd,
			epoch:      e.cache.Epoch(),
		}
		e.cwdMu.Unlock()
	}
	return cwd, posixCwd, nil
}

func (e *Engine) getOrParseProgram(command, scriptName string) (*cachedProgram, error) {
	key := astKey{scriptName: scriptName, command: command}
	e.astMu.RLock()
	if cp, ok := e.astCache[key]; ok {
		e.astMu.RUnlock()
		return cp, nil
	}
	e.astMu.RUnlock()

	p := e.parserPool.Get().(*syntax.Parser)
	prog, err := p.Parse(strings.NewReader(command), scriptName)
	e.parserPool.Put(p)
	if err != nil {
		return nil, err
	}

	hasBg, needsGitBash := analyzeBashAST(prog)
	cp := &cachedProgram{
		prog:          prog,
		hasBackground: hasBg,
		needsGitBash:  needsGitBash,
	}

	// Only cache reasonably sized commands (<= 16 KiB) to bound memory.
	if len(command) <= 16*1024 {
		e.astMu.Lock()
		if len(e.astCache) >= maxASTCacheSize {
			clear(e.astCache)
		}
		e.astCache[key] = cp
		e.astMu.Unlock()
	}
	return cp, nil
}

// analyzeBashAST inspects a parsed Bash AST in a single pass to report:
//   - hasBackground: whether any background job/coprocess prevents safe Runner pooling.
//   - needsGitBash: whether the script uses GNU Bash features outside mvdan/sh's faithful subset on Windows.
func analyzeBashAST(prog *syntax.File) (hasBackground bool, needsGitBash bool) {
	syntax.Walk(prog, func(node syntax.Node) bool {
		if node == nil {
			return false
		}
		switch n := node.(type) {
		case *syntax.Stmt:
			if n.Background || n.Coprocess {
				hasBackground = true
			}
		case *syntax.ProcSubst:
			hasBackground = true
			needsGitBash = true
		case *syntax.CoprocClause:
			hasBackground = true
			needsGitBash = true
		case *syntax.ExtGlob:
			needsGitBash = true
		case *syntax.CallExpr:
			if len(n.Args) == 0 {
				return true
			}
			switch n.Args[0].Lit() {
			case "jobs", "fg", "bg", "disown", "compgen", "complete", "compopt",
				"bind", "history", "fc", "enable", "builtin", "ulimit", "umask",
				"caller", "mapfile", "readarray":
				needsGitBash = true
			case "source", ".":
				if len(n.Args) >= 2 {
					arg := strings.ToLower(astWordText(n.Args[1]))
					if strings.Contains(arg, "bashrc") ||
						strings.Contains(arg, "bash_profile") ||
						strings.Contains(arg, "/etc/profile") ||
						strings.Contains(arg, "nvm") ||
						strings.Contains(arg, "conda") ||
						strings.Contains(arg, "activate") {
						needsGitBash = true
					}
				}
			}
		}
		return true
	})
	return hasBackground, needsGitBash
}

func astWordText(w *syntax.Word) string {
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

func (e *Engine) acquireRunner(cwd string, env expand.Environ) (*pooledRunner, error) {
	if v := e.runnerPool.Get(); v != nil {
		return v.(*pooledRunner), nil
	}
	pr := &pooledRunner{
		slot: &runSlot{},
	}
	// slot.state points permanently to &pr.state so handler callbacks can never observe nil.
	pr.slot.state = &pr.state
	r, err := interp.New(
		interp.Dir(cwd),
		interp.Env(env),
		interp.StdIO(nil, io.Discard, io.Discard),
		interp.SkipExportVars(true),
		interp.ReportCustomBgPID(true),
		interp.CallHandler(e.makeCallHandler(pr.slot)),
		interp.OpenHandler(e.makeOpenHandler(pr.slot)),
		interp.StatHandler(e.makeStatHandler(pr.slot)),
		interp.AccessHandler(e.makeAccessHandler(pr.slot)),
		interp.ReadDirHandler2(e.makeReadDirHandler(pr.slot)),
		interp.ExecHandlers(e.makeExecMiddleware(pr.slot)),
	)
	if err != nil {
		return nil, err
	}
	pr.r = r
	return pr, nil
}

func (e *Engine) releaseRunner(pr *pooledRunner, reuse bool) {
	if pr == nil {
		return
	}
	if !reuse {
		// Release parent-held files when no background subshells remain; leave slot
		// fields intact if a background job is still executing against this Runner.
		if !pr.r.HasActiveBackground() {
			pr.r.DetachForPool()
		}
		return
	}
	pr.stdoutBuf.resetForPool()
	pr.stderrBuf.resetForPool()
	slot := pr.slot
	slot.f = nil
	slot.effOpts = types.RunOptions{}
	slot.baseEnv = nil
	pr.r.DetachForPool()
	e.runnerPool.Put(pr)
}

func (e *Engine) makeCallHandler(slot *runSlot) interp.CallHandlerFunc {
	return func(ctx context.Context, args []string) ([]string, error) {
		if len(args) == 0 {
			return args, nil
		}
		f := slot.f
		slot.state.recordVerb(args[0])

		hc := interp.HandlerCtx(ctx)
		switch args[0] {
		case "pwd":
			// mvdan/sh's `pwd -P` calls filepath.EvalSymlinks directly on virtual POSIX PWD,
			// which fails on Windows. Handle `pwd -P` by resolving symlinks on the native path
			// and converting back to POSIX format.
			if runtime.GOOS == "windows" {
				physical := false
				valid := true
				for _, a := range args[1:] {
					switch a {
					case "-P":
						physical = true
					case "-L":
						physical = false
					default:
						valid = false
					}
				}
				if valid && physical {
					native := resolveShellPath(hc.Dir)
					if realPath, err := filepath.EvalSymlinks(native); err == nil {
						native = realPath
					}
					return []string{"printf", "%s\n", fence.ToPOSIXPath(native)}, nil
				}
			}
		case "cd":
			// In virtual POSIX mode on Windows, translate Windows drive targets (e.g. D:\work)
			// into clean POSIX paths so mvdan/sh updates $PWD and $OLDPWD in POSIX style.
			if runtime.GOOS == "windows" {
				for i := 1; i < len(args); i++ {
					if args[i] == "--" {
						if i+1 < len(args) {
							args[i+1] = toVirtualCDTarget(args[i+1])
						}
						break
					}
					if args[i] == "-L" || args[i] == "-P" {
						continue
					}
					args[i] = toVirtualCDTarget(args[i])
					break
				}
			}
			if f.Enabled() {
				target, hasTarget := extractCDTarget(args[1:], hc.Env)
				if hasTarget && target != "" {
					if _, err := f.ResolvePath(hc.Dir, target); err != nil {
						_, _ = fmt.Fprintf(hc.Stderr, "cd: %v\n", err)
						return []string{"false"}, nil
					}
				}
			}
		case "test", "[":
			// Normalize Windows drive paths inside test/[ so virtual POSIX mode handles both
			// /d/..., /tmp/... AND C:\... seamlessly.
			if runtime.GOOS == "windows" {
				for i := 1; i < len(args); i++ {
					if args[i] == "]" || strings.HasPrefix(args[i], "-") {
						continue
					}
					if isWindowsDrivePath(args[i]) {
						args[i] = fence.ToPOSIXPath(args[i])
					}
				}
			}
		case "pushd":
			if len(args) >= 2 && !strings.HasPrefix(args[1], "-") && !strings.HasPrefix(args[1], "+") {
				if runtime.GOOS == "windows" {
					args[1] = toVirtualCDTarget(args[1])
				}
				if f.Enabled() {
					if _, err := f.ResolvePath(hc.Dir, args[1]); err != nil {
						_, _ = fmt.Fprintf(hc.Stderr, "pushd: %v\n", err)
						return []string{"false"}, nil
					}
				}
			}
		}
		return args, nil
	}
}

func extractCDTarget(args []string, env expand.Environ) (string, bool) {
	i := 0
	for i < len(args) {
		if args[i] == "--" {
			i++
			break
		}
		if args[i] == "-L" || args[i] == "-P" {
			i++
			continue
		}
		break
	}
	rest := args[i:]
	switch len(rest) {
	case 0:
		return env.Get("HOME").Str, true
	case 1:
		if rest[0] == "-" {
			return env.Get("OLDPWD").Str, true
		}
		return rest[0], true
	default:
		// Let mvdan/sh handle invalid cd arity (usage error).
		return "", false
	}
}

func (e *Engine) makeOpenHandler(slot *runSlot) interp.OpenHandlerFunc {
	return func(ctx context.Context, path string, flag int, perm os.FileMode) (io.ReadWriteCloser, error) {
		f := slot.f
		state := slot.state
		hc := interp.HandlerCtx(ctx)
		if runtime.GOOS == "windows" {
			switch path {
			case "/dev/null":
				return os.OpenFile("NUL", flag&^os.O_TRUNC, perm)
			case "/dev/stdin":
				return &nopReadWriteCloser{r: hc.Stdin}, nil
			case "/dev/stdout":
				return &nopReadWriteCloser{w: hc.Stdout}, nil
			case "/dev/stderr":
				return &nopReadWriteCloser{w: hc.Stderr}, nil
			}
		}

		unwrapped := unwrapVirtualPath(hc.Dir, path)
		resolved, err := f.ResolvePath(nativeDir(hc.Dir), resolveShellPath(unwrapped))
		if err != nil {
			return nil, &os.PathError{Op: "open", Path: path, Err: err}
		}

		file, err := os.OpenFile(resolved, flag, perm)
		if err != nil {
			return nil, err
		}

		isWrite := flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC|os.O_APPEND) != 0
		if isWrite {
			writeDir := filepath.Dir(resolved)
			nativeCwd := nativeDir(hc.Dir)
			state.recordWroteDir(writeDir)
			state.recordWroteDir(nativeCwd)
			return &writeBarrierFile{
				File:  file,
				cache: e.cache,
				dirs:  []string{writeDir, nativeCwd},
			}, nil
		}

		return file, nil
	}
}

func (e *Engine) makeStatHandler(slot *runSlot) interp.StatHandlerFunc {
	return func(ctx context.Context, path string, followSymlinks bool) (fs.FileInfo, error) {
		f := slot.f
		hc := interp.HandlerCtx(ctx)
		unwrapped := unwrapVirtualPath(hc.Dir, path)
		if runtime.GOOS == "windows" && unwrapped == "/dev/null" {
			return os.Stat("NUL")
		}
		target := resolveShellPath(unwrapped)
		if f.Enabled() {
			resolved, err := f.ResolvePath(nativeDir(hc.Dir), target)
			if err != nil {
				return nil, err
			}
			target = resolved
		} else if !filepath.IsAbs(target) && hc.Dir != "" {
			target = filepath.Join(nativeDir(hc.Dir), target)
		}
		if !followSymlinks {
			return os.Lstat(target)
		}
		return os.Stat(target)
	}
}

func (e *Engine) makeAccessHandler(slot *runSlot) interp.AccessHandlerFunc {
	defaultAccess := interp.DefaultAccessHandler()
	return func(ctx context.Context, path string, mode interp.AccessMode) error {
		f := slot.f
		hc := interp.HandlerCtx(ctx)
		unwrapped := unwrapVirtualPath(hc.Dir, path)
		if runtime.GOOS == "windows" && unwrapped == "/dev/null" {
			return nil
		}
		target := resolveShellPath(unwrapped)
		if f.Enabled() {
			resolved, err := f.ResolvePath(nativeDir(hc.Dir), target)
			if err != nil {
				return err
			}
			target = resolved
		} else if !filepath.IsAbs(target) && hc.Dir != "" {
			target = filepath.Join(nativeDir(hc.Dir), target)
		}
		if runtime.GOOS == "windows" {
			return checkWindowsAccess(target, mode)
		}
		return defaultAccess(ctx, target, mode)
	}
}

func (e *Engine) makeReadDirHandler(slot *runSlot) interp.ReadDirHandlerFunc2 {
	return func(ctx context.Context, path string) ([]fs.DirEntry, error) {
		f := slot.f
		hc := interp.HandlerCtx(ctx)
		unwrapped := unwrapVirtualPath(hc.Dir, path)
		target := resolveShellPath(unwrapped)
		if f.Enabled() {
			resolved, err := f.ResolvePath(nativeDir(hc.Dir), target)
			if err != nil {
				return nil, err
			}
			target = resolved
		} else if !filepath.IsAbs(target) && hc.Dir != "" {
			target = filepath.Join(nativeDir(hc.Dir), target)
		}
		return os.ReadDir(target)
	}
}

func (e *Engine) makeExecMiddleware(slot *runSlot) func(next interp.ExecHandlerFunc) interp.ExecHandlerFunc {
	return func(_ interp.ExecHandlerFunc) interp.ExecHandlerFunc {
		return func(ctx context.Context, args []string) error {
			if len(args) == 0 {
				return nil
			}
			f := slot.f
			effOpts := slot.effOpts
			baseEnv := slot.baseEnv
			state := slot.state
			hc := interp.HandlerCtx(ctx)
			name := args[0]
			cmdArgs := args[1:]
			state.recordVerb(name)

			fallbackReason := ""
			if isTier0Builtin(name) && !isBuiltinDisabled(effOpts, name) {
				if name == "fetch" {
					// fetch never falls back externally and performs network I/O; release $! immediately.
					interp.ReportBgPID(ctx, 0)
				}
				outcome := e.runBuiltin(ctx, hc, name, cmdArgs, effOpts, f)
				if outcome.handled {
					interp.ReportBgPID(ctx, 0)
					state.markBuiltin(outcome.cacheHit)
					if outcome.exitCode != 0 {
						return interp.ExitStatus(uint8(outcome.exitCode))
					}
					return nil
				}
				// Fail-closed: unrecognized flag/mode triggered external fallback!
				// Do NOT call ReportBgPID(0) here so the external ProcessRunner reports its real OS PID.
				state.markFallback()
				fallbackReason = outcome.fallbackReason
			}

			// Delegate to external ProcessRunner.
			if e.runner == nil {
				interp.ReportBgPID(ctx, 0)
				if fallbackReason != "" {
					_, _ = fmt.Fprintf(hc.Stderr, "%s: %s (no external process runner available)\n", name, fallbackReason)
					return interp.ExitStatus(2)
				}
				_, _ = fmt.Fprintf(hc.Stderr, "%s: external process runner not configured\n", name)
				return interp.ExitStatus(127)
			}

			nativeCwd := nativeDir(hc.Dir)
			childOpts := effOpts
			childOpts.Cwd = nativeCwd
			childOpts.Env = collectExportedEnvOverrides(hc.Env, baseEnv, effOpts.Env)
			childOpts.Stdin = hc.Stdin
			childOpts.Stdout = hc.Stdout
			childOpts.Stderr = hc.Stderr
			childOpts.OnStartPID = func(pid int) {
				interp.ReportBgPID(ctx, pid)
			}
			// Guarantee $! never deadlocks if external spawn fails before CreateProcess succeeds.
			defer interp.ReportBgPID(ctx, 0)

			extRes := e.runner.ExecExternal(ctx, name, cmdArgs, childOpts)
			// Synchronously bump write barrier after any external command.
			e.bumpBarrierFor(nativeCwd, f)
			state.markExternal(extRes)

			if extRes.Stdout != "" {
				_, _ = io.WriteString(hc.Stdout, extRes.Stdout)
			}
			if extRes.Stderr != "" {
				_, _ = io.WriteString(hc.Stderr, extRes.Stderr)
			} else if extRes.ExitCode != 0 && extRes.Error != "" &&
				!(errors.Is(ctx.Err(), context.Canceled) && extRes.Error == context.Canceled.Error()) {
				_, _ = fmt.Fprintf(hc.Stderr, "%s\n", extRes.Error)
			}

			if extRes.ExitCode != 0 {
				code := extRes.ExitCode
				if code < 0 || code > 255 {
					code = 1
				}
				return interp.ExitStatus(uint8(code))
			}
			return nil
		}
	}
}

func (e *Engine) bumpBarrierFor(cwd string, f *fence.Fence) {
	if f != nil && f.Enabled() {
		e.cache.BumpWriteBarrier(f.Root())
		return
	}
	e.cache.BumpWriteBarrier(cwd)
}

func (e *Engine) finishResult(
	res types.RunResult,
	exitCode int,
	stdout, stderr, errMsg, verb string,
	start time.Time,
	opts types.RunOptions,
	fallback bool,
) types.RunResult {
	res.ExitCode = exitCode
	res.Stdout = stdout
	res.Stderr = stderr
	res.Error = errMsg
	res.Fallback = fallback
	res.DurationMs = elapsedMs(start)
	return e.postProcessResult(res, verb, opts)
}

func (e *Engine) postProcessResult(res types.RunResult, verb string, opts types.RunOptions) types.RunResult {
	bytesSaved := 0
	if e.filter != nil && opts.MaxOutput >= 0 {
		maxBytes := opts.MaxOutput
		if maxBytes == 0 {
			maxBytes = defaultMaxOutput
		}
		cleanOut, cleanErr, truncated, spillPath, saved := e.filter.CleanAndTrim(res.Stdout, res.Stderr, maxBytes)
		res.Stdout = cleanOut
		res.Stderr = cleanErr
		res.Truncated = res.Truncated || truncated
		if spillPath != "" {
			res.SpillPath = spillPath
		}
		bytesSaved = saved
	}

	if e.metrics != nil {
		e.metrics.Record(types.MetricsEvent{
			Timestamp:  time.Now(),
			Verb:       verb,
			Tier:       res.Tier,
			DurationMs: res.DurationMs,
			ExitCode:   res.ExitCode,
			CacheHit:   res.CacheHit,
			Fallback:   res.Fallback,
			BytesSaved: bytesSaved,
			Detached:   res.DetachedPipe,
		})
	}
	return res
}

func isBuiltinDisabled(opts types.RunOptions, name string) bool {
	if len(opts.NoBuiltin) == 0 {
		return false
	}
	return opts.NoBuiltin["*"] || opts.NoBuiltin[name]
}

func nativeDir(dir string) string {
	return resolveShellPath(dir)
}

var (
	msysRootOnce sync.Once
	msysRootDir  string
)

func gitBashMSYSRoot() string {
	if runtime.GOOS != "windows" {
		return ""
	}
	msysRootOnce.Do(func() {
		bashExe := winproc.DetectGitBash()
		if bashExe == "" {
			return
		}
		clean := filepath.Clean(bashExe)
		parent := filepath.Dir(clean)
		base := strings.ToLower(filepath.Base(parent))
		if base == "bin" {
			grand := filepath.Dir(parent)
			if strings.EqualFold(filepath.Base(grand), "usr") {
				msysRootDir = filepath.Dir(grand)
			} else {
				msysRootDir = grand
			}
		}
	})
	return msysRootDir
}

// resolveShellPath converts MSYS2/Git Bash paths (/c/..., /d/..., /tmp/..., /usr/bin/..., /bin/..., /etc/..., /)
// to native Windows paths so stat, access, open, readdir, and [[ ... ]] match Git Bash seamlessly.
func resolveShellPath(p string) string {
	target := fence.NormalizePOSIXPath(p)
	if runtime.GOOS != "windows" || !strings.HasPrefix(target, "/") {
		return target
	}
	root := gitBashMSYSRoot()
	if root == "" {
		return target
	}
	var mapped string
	switch {
	case target == "/":
		return root
	case target == "/bin":
		mapped = filepath.Join(root, "usr", "bin")
	case strings.HasPrefix(target, "/bin/"):
		mapped = filepath.Join(root, "usr", "bin", filepath.FromSlash(target[len("/bin/"):]))
	case target == "/usr" || strings.HasPrefix(target, "/usr/"),
		target == "/etc" || strings.HasPrefix(target, "/etc/"),
		target == "/mingw64" || strings.HasPrefix(target, "/mingw64/"):
		mapped = filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(target, "/")))
	default:
		return target
	}
	if _, err := os.Lstat(mapped); err == nil {
		return mapped
	}
	if !strings.HasSuffix(strings.ToLower(mapped), ".exe") {
		if _, err := os.Lstat(mapped + ".exe"); err == nil {
			return mapped + ".exe"
		}
	}
	return mapped
}

func checkWindowsAccess(target string, mode interp.AccessMode) error {
	info, err := os.Stat(target)
	if err != nil {
		return err
	}
	m := info.Mode()
	if mode&interp.AccessRead != 0 && m&0o400 == 0 {
		return fmt.Errorf("file is not readable")
	}
	if mode&interp.AccessWrite != 0 && m&0o200 == 0 {
		return fmt.Errorf("file is not writable")
	}
	if mode&interp.AccessExec != 0 {
		if info.IsDir() || m&0o100 != 0 || isWindowsExecutableFile(target) {
			return nil
		}
		return fmt.Errorf("file is not executable")
	}
	return nil
}

func isWindowsExecutableFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".exe", ".com", ".bat", ".cmd", ".ps1", ".vbs", ".js", ".msc":
		return true
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var hdr [2]byte
	n, _ := f.Read(hdr[:])
	return n == 2 && hdr[0] == '#' && hdr[1] == '!'
}

func isWindowsDrivePath(p string) bool {
	return len(p) >= 2 && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) && p[1] == ':'
}

func toVirtualCDTarget(p string) string {
	if p == "" || p == "-" {
		return p
	}
	if isWindowsDrivePath(p) {
		return fence.ToPOSIXPath(p)
	}
	return p
}

// unwrapVirtualPath recovers a Windows drive path (e.g. C:\foo or D:/bar) when mvdan/sh
// in virtual POSIX mode joined it onto hc.Dir (producing /d/work/C:\foo).
func unwrapVirtualPath(hcDir, rawPath string) string {
	if runtime.GOOS != "windows" || hcDir == "" {
		return rawPath
	}
	prefix := strings.TrimRight(hcDir, "/") + "/"
	if strings.HasPrefix(rawPath, prefix) {
		rest := rawPath[len(prefix):]
		if isWindowsDrivePath(rest) {
			return rest
		}
	}
	return rawPath
}

type envEntry struct {
	name string
	vr   expand.Variable
}

// fastEnviron implements expand.Environ with O(1) lookups (case-insensitive on Windows
// to match mvdan/sh's Windows overlayEnviron and enforce ReadOnly attributes consistently)
// and a zero-allocation flat slice for Each.
type fastEnviron struct {
	entries       []envEntry
	exportedByKey map[string]expand.Variable
	localsByKey   map[string]expand.Variable
}

func normEnvKey(s string) string {
	if runtime.GOOS != "windows" {
		return s
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; c >= 'a' && c <= 'z' {
			return strings.ToUpper(s)
		}
	}
	return s
}

func (e *fastEnviron) Get(name string) expand.Variable {
	nk := normEnvKey(name)
	if vr, ok := e.exportedByKey[nk]; ok {
		return vr
	}
	if vr, ok := e.localsByKey[nk]; ok {
		return vr
	}
	return expand.Variable{}
}

func (e *fastEnviron) Each(fn func(name string, vr expand.Variable) bool) {
	for i := range e.entries {
		if !fn(e.entries[i].name, e.entries[i].vr) {
			return
		}
	}
}

// overlayFastEnviron layers per-call exported env overrides atop a shared
// immutable base *fastEnviron without copying the full OS environment.
type overlayFastEnviron struct {
	base          *fastEnviron
	exportedByKey map[string]expand.Variable
	extraEntries  []envEntry
}

func (o *overlayFastEnviron) Get(name string) expand.Variable {
	if len(o.exportedByKey) > 0 {
		if vr, ok := o.exportedByKey[normEnvKey(name)]; ok {
			return vr
		}
	}
	return o.base.Get(name)
}

func (o *overlayFastEnviron) Each(fn func(name string, vr expand.Variable) bool) {
	for i := range o.base.entries {
		ent := o.base.entries[i]
		if len(o.exportedByKey) > 0 {
			if _, shadowed := o.exportedByKey[normEnvKey(ent.name)]; shadowed {
				continue
			}
		}
		if !fn(ent.name, ent.vr) {
			return
		}
	}
	for i := range o.extraEntries {
		if !fn(o.extraEntries[i].name, o.extraEntries[i].vr) {
			return
		}
	}
}

func (e *Engine) getEnvSnapshot(sandbox bool) *envSnapshot {
	e.envMu.RLock()
	if sandbox {
		if e.sandboxEnvSnap != nil {
			snap := e.sandboxEnvSnap
			e.envMu.RUnlock()
			return snap
		}
	} else {
		if e.baseEnvSnap != nil {
			snap := e.baseEnvSnap
			e.envMu.RUnlock()
			return snap
		}
	}
	e.envMu.RUnlock()

	snap := buildBaseEnvSnapshot(sandbox)

	e.envMu.Lock()
	if sandbox {
		if e.sandboxEnvSnap == nil {
			e.sandboxEnvSnap = snap
		}
		snap = e.sandboxEnvSnap
	} else {
		if e.baseEnvSnap == nil {
			e.baseEnvSnap = snap
		}
		snap = e.baseEnvSnap
	}
	e.envMu.Unlock()
	return snap
}

func (e *Engine) getBashEnviron(extra map[string]string, sandbox bool) (expand.Environ, map[string]string) {
	snap := e.getEnvSnapshot(sandbox)
	if len(extra) == 0 {
		return snap.env, snap.baseMap
	}

	ov := &overlayFastEnviron{
		base:          snap.env,
		exportedByKey: make(map[string]expand.Variable, len(extra)),
		extraEntries:  make([]envEntry, 0, len(extra)),
	}
	baseMap := make(map[string]string, len(snap.baseMap)+len(extra))
	for k, v := range snap.baseMap {
		baseMap[k] = v
	}
	extraIdx := make(map[string]int, len(extra))
	for k, v := range extra {
		nk := normEnvKey(k)
		val := v
		if runtime.GOOS == "windows" {
			if nk == "PATH" && !sandbox {
				val = winproc.AugmentWindowsPath(v)
			} else if nk == "HOME" && v != "" {
				val = fence.ToPOSIXPath(v)
			}
		}
		vr := expand.Variable{Set: true, Exported: true, Kind: expand.String, Str: val}
		ov.exportedByKey[nk] = vr
		if idx, dup := extraIdx[nk]; dup {
			ov.extraEntries[idx] = envEntry{name: k, vr: vr}
		} else {
			extraIdx[nk] = len(ov.extraEntries)
			ov.extraEntries = append(ov.extraEntries, envEntry{name: k, vr: vr})
		}
		baseMap[nk] = val
	}
	return ov, baseMap
}

func buildBaseEnvSnapshot(sandbox bool) *envSnapshot {
	osEnv := os.Environ()
	merged := make(map[string]string, len(osEnv)+8)
	keyOrder := make([]string, 0, len(osEnv)+8)
	origKey := make(map[string]string, len(osEnv)+8)

	set := func(k, v string) {
		nk := normEnvKey(k)
		if _, exists := merged[nk]; !exists {
			keyOrder = append(keyOrder, nk)
			origKey[nk] = k
		}
		merged[nk] = v
	}

	for _, kv := range osEnv {
		if k, v, ok := strings.Cut(kv, "="); ok {
			set(k, v)
		}
	}

	if runtime.GOOS == "windows" {
		if !sandbox {
			if pVal, ok := merged["PATH"]; ok {
				set("PATH", winproc.AugmentWindowsPath(pVal))
			} else if dirs := winproc.GitBashBinDirs(); len(dirs) > 0 {
				set("PATH", strings.Join(dirs, ";"))
			}
		}
		// Match Git Bash: inside the shell, $HOME and ~ are POSIX (/c/Users/...).
		homeVal := merged["HOME"]
		if homeVal == "" {
			if up, ok := merged["USERPROFILE"]; ok && up != "" {
				homeVal = up
			} else if homeDir, herr := os.UserHomeDir(); herr == nil && homeDir != "" {
				homeVal = homeDir
			}
		}
		if homeVal != "" {
			set("HOME", fence.ToPOSIXPath(homeVal))
		}
		if _, hasMsys := merged["MSYSTEM"]; !hasMsys {
			set("MSYSTEM", "MINGW64")
		}
		if _, hasShell := merged["SHELL"]; !hasShell {
			set("SHELL", "/usr/bin/bash")
		}
	}

	// Increment SHLVL like GNU Bash.
	shlvl := 1
	if cur, ok := merged["SHLVL"]; ok {
		if n, err := strconv.Atoi(strings.TrimSpace(cur)); err == nil && n >= 0 {
			shlvl = n + 1
		}
	}
	set("SHLVL", strconv.Itoa(shlvl))

	// Populate unexported GNU Bash identity variables (matching `bash -c` semantics).
	hostType := runtime.GOARCH
	switch hostType {
	case "amd64":
		hostType = "x86_64"
	case "arm64":
		hostType = "aarch64"
	case "386":
		hostType = "i686"
	}
	osType := runtime.GOOS
	if osType == "windows" {
		osType = "msys"
	}
	machType := hostType + "-pc-" + osType
	hostName, _ := os.Hostname()

	locals := map[string]expand.Variable{
		"BASH": {
			Set:  true,
			Kind: expand.String,
			Str:  "/usr/bin/bash",
		},
		"BASH_VERSION": {
			Set:  true,
			Kind: expand.String,
			Str:  "5.2.0(1)-release",
		},
		"BASH_VERSINFO": {
			Set:      true,
			ReadOnly: true,
			Kind:     expand.Indexed,
			List:     []string{"5", "2", "0", "1", "release", machType},
		},
		"BASH_SUBSHELL": {
			Set:  true,
			Kind: expand.String,
			Str:  "0",
		},
		"BASHPID": {
			Set:  true,
			Kind: expand.String,
			Str:  strconv.Itoa(os.Getpid()),
		},
		"OSTYPE": {
			Set:  true,
			Kind: expand.String,
			Str:  osType,
		},
		"HOSTTYPE": {
			Set:  true,
			Kind: expand.String,
			Str:  hostType,
		},
		"MACHTYPE": {
			Set:  true,
			Kind: expand.String,
			Str:  machType,
		},
		"HOSTNAME": {
			Set:  true,
			Kind: expand.String,
			Str:  hostName,
		},
	}
	if runtime.GOOS == "windows" {
		// On Windows os.Getuid() returns -1; provide valid non-negative POSIX UID/EUID/GID.
		for _, idVar := range []string{"UID", "EUID", "GID"} {
			locals[idVar] = expand.Variable{
				Set:      true,
				ReadOnly: true,
				Kind:     expand.String,
				Str:      "1000",
			}
		}
	}

	exportedByKey := make(map[string]expand.Variable, len(keyOrder))
	entries := make([]envEntry, 0, len(keyOrder)+len(locals))
	for _, nk := range keyOrder {
		name := origKey[nk]
		vr := expand.Variable{Set: true, Exported: true, Kind: expand.String, Str: merged[nk]}
		exportedByKey[nk] = vr
		entries = append(entries, envEntry{name: name, vr: vr})
	}
	localsByKey := make(map[string]expand.Variable, len(locals))
	for name, vr := range locals {
		nk := normEnvKey(name)
		localsByKey[nk] = vr
		if _, exists := exportedByKey[nk]; exists {
			continue
		}
		entries = append(entries, envEntry{name: name, vr: vr})
	}

	return &envSnapshot{
		env: &fastEnviron{
			entries:       entries,
			exportedByKey: exportedByKey,
			localsByKey:   localsByKey,
		},
		baseMap: merged,
	}
}

func collectExportedEnvOverrides(env expand.Environ, baseEnv map[string]string, initialExtra map[string]string) map[string]string {
	if env == nil {
		if len(initialExtra) == 0 {
			return nil
		}
		out := make(map[string]string, len(initialExtra))
		for k, v := range initialExtra {
			out[k] = v
		}
		return out
	}
	var out map[string]string
	var outKeyByNorm map[string]string
	var initialKeys map[string]struct{}
	if len(initialExtra) > 0 {
		out = make(map[string]string, len(initialExtra))
		outKeyByNorm = make(map[string]string, len(initialExtra))
		initialKeys = make(map[string]struct{}, len(initialExtra))
		for k := range initialExtra {
			initialKeys[normEnvKey(k)] = struct{}{}
		}
	}
	env.Each(func(name string, vr expand.Variable) bool {
		if name == "PWD" || name == "OLDPWD" {
			return true
		}
		nk := normEnvKey(name)
		if vr.IsSet() && vr.Exported {
			val := vr.String()
			_, isInitial := initialKeys[nk]
			if baseVal, exists := baseEnv[nk]; isInitial || !exists || baseVal != val {
				if out == nil {
					out = make(map[string]string, 4)
					outKeyByNorm = make(map[string]string, 4)
				}
				if prevKey, ok := outKeyByNorm[nk]; ok && prevKey != name {
					delete(out, prevKey)
				}
				out[name] = val
				outKeyByNorm[nk] = name
			} else if outKeyByNorm != nil {
				if prevKey, ok := outKeyByNorm[nk]; ok {
					delete(out, prevKey)
					delete(outKeyByNorm, nk)
				}
			}
			return true
		}
		// Match mvdan/sh execEnv: an unexported set var or unset tombstone hides outer exports.
		if (vr.IsSet() || !vr.Local) && outKeyByNorm != nil {
			if prevKey, ok := outKeyByNorm[nk]; ok {
				delete(out, prevKey)
				delete(outKeyByNorm, nk)
			}
		}
		return true
	})
	return out
}

func elapsedMs(start time.Time) float64 {
	return float64(time.Since(start).Microseconds()) / 1000.0
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) WriteString(s string) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.WriteString(s)
}

func (b *syncBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len() == 0 {
		return ""
	}
	return b.buf.String()
}

func (b *syncBuffer) resetForPool() {
	b.mu.Lock()
	if b.buf.Cap() > 64*1024 {
		b.buf = bytes.Buffer{}
	} else {
		b.buf.Reset()
	}
	b.mu.Unlock()
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

type nopReadWriteCloser struct {
	r io.Reader
	w io.Writer
}

func (n *nopReadWriteCloser) Read(p []byte) (int, error) {
	if n.r == nil {
		return 0, io.EOF
	}
	return n.r.Read(p)
}

func (n *nopReadWriteCloser) Write(p []byte) (int, error) {
	if n.w == nil {
		return len(p), nil
	}
	return n.w.Write(p)
}

func (n *nopReadWriteCloser) Close() error {
	return nil
}

type writeBarrierFile struct {
	*os.File
	cache *cache.WorkspaceCache
	dirs  []string
	once  sync.Once
}

// OSFile exposes the underlying *os.File so mvdan/sh can use it directly for
// read/write redirections (<>) without creating an intermediate os.Pipe.
func (w *writeBarrierFile) OSFile() *os.File {
	return w.File
}

func (w *writeBarrierFile) Close() error {
	var err error
	w.once.Do(func() {
		err = w.File.Close()
		for _, d := range w.dirs {
			w.cache.BumpWriteBarrier(d)
		}
	})
	return err
}

type execState struct {
	mu           sync.Mutex
	builtin      bool
	external     bool
	cacheHit     bool
	fallback     bool
	detPipe      bool
	detPID       int
	encFallback  string
	timedOut     bool
	firstVerb    string
	wroteDirs    map[string]struct{}
}

func (s *execState) reset() {
	s.mu.Lock()
	s.builtin = false
	s.external = false
	s.cacheHit = false
	s.fallback = false
	s.detPipe = false
	s.detPID = 0
	s.encFallback = ""
	s.timedOut = false
	s.firstVerb = ""
	clear(s.wroteDirs)
	s.mu.Unlock()
}

func (s *execState) recordVerb(v string) {
	s.mu.Lock()
	if s.firstVerb == "" {
		s.firstVerb = v
	}
	s.mu.Unlock()
}

func (s *execState) verb() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.firstVerb
}

func (s *execState) markBuiltin(cacheHit bool) {
	s.mu.Lock()
	s.builtin = true
	if cacheHit {
		s.cacheHit = true
	}
	s.mu.Unlock()
}

func (s *execState) markFallback() {
	s.mu.Lock()
	s.fallback = true
	s.mu.Unlock()
}

func (s *execState) markExternal(res types.RunResult) {
	s.mu.Lock()
	s.external = true
	if res.DetachedPipe {
		s.detPipe = true
		if res.DetachedPID != 0 {
			s.detPID = res.DetachedPID
		}
	}
	if res.EncodingFallback != "" {
		s.encFallback = res.EncodingFallback
	}
	if res.TimedOut {
		s.timedOut = true
	}
	if res.Fallback {
		s.fallback = true
	}
	s.mu.Unlock()
}

func (s *execState) recordWroteDir(dir string) {
	if dir == "" {
		return
	}
	s.mu.Lock()
	if s.wroteDirs == nil {
		s.wroteDirs = make(map[string]struct{}, 4)
	}
	s.wroteDirs[dir] = struct{}{}
	s.mu.Unlock()
}

func (s *execState) snapshotWroteDirs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.wroteDirs) == 0 {
		return nil
	}
	out := make([]string, 0, len(s.wroteDirs))
	for d := range s.wroteDirs {
		out = append(out, d)
	}
	return out
}

func (s *execState) usedBuiltin() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.builtin
}

func (s *execState) usedExternal() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.external
}

func (s *execState) hasCacheHit() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cacheHit
}

func (s *execState) hasFallback() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fallback
}

func (s *execState) detachedPipe() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.detPipe
}

func (s *execState) detachedPID() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.detPID
}

func (s *execState) encodingFallback() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.encFallback
}

func (s *execState) isTimedOut() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.timedOut
}
