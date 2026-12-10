//go:build windows

package winproc

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"

	"gofastsh/internal/types"
)

type warmWorker struct {
	id    string
	kind  string // "warm_powershell" or "warm_gitbash"
	shell string // "powershell" or "gitbash"

	execMu  sync.Mutex // serializes commands on this worker
	stateMu sync.Mutex // guards cur so KillSession/Close never block on execMu
	cur     *workerProc
}

type workerProc struct {
	job       windows.Handle
	pid       int
	command   string
	startedAt time.Time

	procDone chan struct{}
	exitCode atomic.Int32

	inMu    sync.Mutex
	inWrite windows.Handle

	outRead windows.Handle
	errRead windows.Handle
	outCh   chan []byte
	errCh   chan []byte
	outDone chan struct{}
	errDone chan struct{}

	cwdMu   sync.Mutex
	lastCwd string

	stop      atomic.Bool
	killCh    chan struct{}
	closeOnce sync.Once
}

func newWarmWorker(id, kind, shell string) *warmWorker {
	return &warmWorker{
		id:    id,
		kind:  kind,
		shell: shell,
	}
}

func (w *warmWorker) sessionInfo() (types.SessionInfo, bool) {
	w.stateMu.Lock()
	p := w.cur
	w.stateMu.Unlock()
	if p == nil {
		return types.SessionInfo{}, false
	}

	alive := p.isAlive()
	p.cwdMu.Lock()
	cwd := p.lastCwd
	p.cwdMu.Unlock()

	return types.SessionInfo{
		ID:        w.id,
		Kind:      w.kind,
		PID:       p.pid,
		Command:   p.command,
		Cwd:       cwd,
		StartedAt: p.startedAt,
		Alive:     alive,
	}, true
}

func (w *warmWorker) kill() bool {
	w.stateMu.Lock()
	p := w.cur
	w.cur = nil
	w.stateMu.Unlock()
	if p == nil {
		return false
	}
	p.kill()
	return true
}

func (w *warmWorker) detachIfSame(target *workerProc) {
	w.stateMu.Lock()
	if w.cur == target {
		w.cur = nil
	}
	w.stateMu.Unlock()
}

func (p *workerProc) isAlive() bool {
	if p == nil || p.stop.Load() {
		return false
	}
	select {
	case <-p.procDone:
		return false
	default:
		return true
	}
}

func (p *workerProc) setCwd(cwd string) {
	p.cwdMu.Lock()
	p.lastCwd = cwd
	p.cwdMu.Unlock()
}

func (p *workerProc) writeStdin(data []byte) error {
	p.inMu.Lock()
	defer p.inMu.Unlock()
	if p.inWrite == 0 || p.stop.Load() {
		return errors.New("worker stdin closed")
	}
	remaining := data
	for len(remaining) > 0 {
		var written uint32
		if err := windows.WriteFile(p.inWrite, remaining, &written, nil); err != nil {
			return err
		}
		if written == 0 {
			return errors.New("short write to worker stdin")
		}
		remaining = remaining[written:]
	}
	return nil
}

func (p *workerProc) exitCodeWait(wait time.Duration) int {
	select {
	case <-p.procDone:
		if ec := p.exitCode.Load(); ec >= 0 {
			return int(ec)
		}
		return 1
	case <-time.After(wait):
		return 1
	}
}

func (p *workerProc) kill() {
	p.closeOnce.Do(func() {
		p.stop.Store(true)
		close(p.killCh)

		p.inMu.Lock()
		if p.inWrite != 0 && p.inWrite != windows.InvalidHandle {
			_ = windows.CloseHandle(p.inWrite)
			p.inWrite = 0
		}
		p.inMu.Unlock()

		if p.job != 0 && p.job != windows.InvalidHandle {
			_ = windows.TerminateJobObject(p.job, 1)
		}

		// Cancel any blocked ReadFile on stdout/stderr before closing their handles.
		cancelReader := func(h windows.Handle, done <-chan struct{}) {
			if h == 0 || h == windows.InvalidHandle {
				return
			}
			for {
				select {
				case <-done:
					_ = windows.CloseHandle(h)
					return
				default:
				}
				_ = windows.CancelIoEx(h, nil)
				select {
				case <-done:
					_ = windows.CloseHandle(h)
					return
				case <-time.After(5 * time.Millisecond):
				}
			}
		}
		cancelReader(p.outRead, p.outDone)
		cancelReader(p.errRead, p.errDone)

		select {
		case <-p.procDone:
		case <-time.After(2 * time.Second):
		}

		if p.job != 0 && p.job != windows.InvalidHandle {
			_ = windows.CloseHandle(p.job)
			p.job = 0
		}
	})
}

func startStreamPump(h windows.Handle, ch chan []byte, done chan struct{}, stop *atomic.Bool, killCh <-chan struct{}) {
	defer close(ch)
	defer close(done)
	buf := make([]byte, 32*1024)
	for {
		if stop.Load() {
			return
		}
		var n uint32
		err := windows.ReadFile(h, buf, &n, nil)
		if n > 0 {
			cp := make([]byte, n)
			copy(cp, buf[:n])
			select {
			case ch <- cp:
			case <-killCh:
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// ExecWarmShell executes a script on a Tier-1 persistent warm shell worker ("powershell" or "gitbash").
// Workers are lazily started on first use, serialized per shell kind, and automatically restarted
// if a command times out or terminates the shell.
func (r *Runner) ExecWarmShell(ctx context.Context, shellKind string, script string, opts types.RunOptions) types.RunResult {
	start := time.Now()
	if ctx == nil {
		ctx = context.Background()
	}

	res := types.RunResult{
		Command: script,
		Tier:    "tier1_warm",
	}

	r.mu.Lock()
	isClosed := r.closed
	r.mu.Unlock()
	if isClosed {
		res.ExitCode = 1
		res.Error = "runner is closed"
		res.DurationMs = elapsedMs(start)
		return res
	}

	normKind, worker, err := r.selectWarmWorker(shellKind)
	if err != nil {
		res.ExitCode = 1
		res.Error = err.Error()
		res.DurationMs = elapsedMs(start)
		return res
	}

	// Enforce optional --root directory containment before touching any worker.
	resolvedCwd, err := resolveAndCheckCwd(opts.Root, opts.Cwd)
	if err != nil {
		res.ExitCode = 1
		res.Error = err.Error()
		res.DurationMs = elapsedMs(start)
		return res
	}

	// Sandboxed requests must not execute inside an unsandboxed persistent host shell;
	// degrade cleanly to isolated one-shot ExecExternal with Sandbox=true.
	if opts.Sandbox {
		return r.execSandboxedShellOneShot(ctx, normKind, script, opts)
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultExecTimeout
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := execCtx.Err(); err != nil {
		res.TimedOut = true
		res.ExitCode = 124
		res.Error = err.Error()
		res.DurationMs = elapsedMs(start)
		return res
	}

	worker.execMu.Lock()
	defer worker.execMu.Unlock()

	// Re-check runner closed after acquiring worker lock.
	r.mu.Lock()
	isClosed = r.closed
	r.mu.Unlock()
	if isClosed {
		res.ExitCode = 1
		res.Error = "runner is closed"
		res.DurationMs = elapsedMs(start)
		return res
	}

	p, err := r.ensureWarmWorker(execCtx, worker, resolvedCwd)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			res.TimedOut = true
			res.ExitCode = 124
		} else {
			res.ExitCode = 1
		}
		res.Error = err.Error()
		res.DurationMs = elapsedMs(start)
		return res
	}

	token := randomHexToken(8)
	payload := buildWarmPayload(normKind, script, resolvedCwd, opts.Env, token)

	if err := p.writeStdin([]byte(payload)); err != nil {
		// Worker died between commands; recycle once transparently.
		worker.detachIfSame(p)
		p.kill()

		p, err = r.ensureWarmWorker(execCtx, worker, resolvedCwd)
		if err != nil {
			res.ExitCode = 1
			res.Error = err.Error()
			res.DurationMs = elapsedMs(start)
			return res
		}
		if err := p.writeStdin([]byte(payload)); err != nil {
			worker.detachIfSame(p)
			p.kill()
			res.ExitCode = 1
			res.Error = fmt.Sprintf("write to warm %s worker: %v", normKind, err)
			res.DurationMs = elapsedMs(start)
			return res
		}
	}

	p.setCwd(resolvedCwd)

	outSentinel := fmt.Sprintf("__GOFASTSH_DONE_%s__:", token)
	errSentinel := fmt.Sprintf("__GOFASTSH_ERR_DONE_%s__", token)
	outCol := newStreamCollector(outSentinel)
	errCol := newStreamCollector(errSentinel)

	outCh := p.outCh
	errCh := p.errCh

	for !(outCol.matched && errCol.matched) {
		if outCh == nil && errCh == nil {
			// Worker exited before printing sentinels (e.g. script called `exit N` or crashed).
			ec := p.exitCodeWait(2 * time.Second)
			worker.detachIfSame(p)
			p.kill()

			applyDecodedOutputs(&res, outCol.buf, errCol.buf, opts.FallbackEnc)
			res.Truncated = outCol.truncated || errCol.truncated
			res.ExitCode = ec
			res.DurationMs = elapsedMs(start)
			return res
		}

		select {
		case <-execCtx.Done():
			worker.detachIfSame(p)
			p.kill()

			applyDecodedOutputs(&res, outCol.buf, errCol.buf, opts.FallbackEnc)
			res.Truncated = outCol.truncated || errCol.truncated
			res.TimedOut = true
			res.ExitCode = 124
			res.Error = execCtx.Err().Error()
			res.DurationMs = elapsedMs(start)
			return res

		case chunk, ok := <-outCh:
			if !ok {
				outCh = nil
				continue
			}
			if outCol.append(chunk) {
				// Stop reading stdout until next command; wait for stderr sentinel.
				outCh = nil
			}

		case chunk, ok := <-errCh:
			if !ok {
				errCh = nil
				continue
			}
			if errCol.append(chunk) {
				errCh = nil
			}
		}
	}

	exitCode, parseErr := strconv.Atoi(strings.TrimSpace(outCol.suffix))
	if parseErr != nil {
		exitCode = 1
	}

	applyDecodedOutputs(&res, outCol.buf, errCol.buf, opts.FallbackEnc)
	res.Truncated = outCol.truncated || errCol.truncated
	res.ExitCode = exitCode
	res.DurationMs = elapsedMs(start)
	return res
}

func (r *Runner) selectWarmWorker(shellKind string) (string, *warmWorker, error) {
	switch strings.ToLower(strings.TrimSpace(shellKind)) {
	case "powershell", "ps", "pwsh":
		return "powershell", r.psWorker, nil
	case "gitbash", "bash", "git-bash":
		return "gitbash", r.bashWorker, nil
	default:
		return "", nil, fmt.Errorf("unsupported warm shell kind %q (expected \"powershell\" or \"gitbash\")", shellKind)
	}
}

func (r *Runner) execSandboxedShellOneShot(ctx context.Context, normKind, script string, opts types.RunOptions) types.RunResult {
	var res types.RunResult
	switch normKind {
	case "powershell":
		res = r.ExecExternal(ctx, "powershell.exe", []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-Command", script}, opts)
	case "gitbash":
		bashPath := DetectGitBash()
		if bashPath == "" {
			return types.RunResult{
				Command:  script,
				ExitCode: 1,
				Tier:     "tier2_exec",
				Fallback: true,
				Error:    "git bash not found",
			}
		}
		res = r.ExecExternal(ctx, bashPath, []string{"--noprofile", "--norc", "-c", strings.ReplaceAll(script, "\r\n", "\n")}, opts)
	}
	res.Command = script
	res.Fallback = true
	return res
}

func (r *Runner) ensureWarmWorker(ctx context.Context, worker *warmWorker, initialCwd string) (*workerProc, error) {
	worker.stateMu.Lock()
	existing := worker.cur
	worker.stateMu.Unlock()

	if existing != nil && existing.isAlive() {
		return existing, nil
	}
	if existing != nil {
		worker.detachIfSame(existing)
		existing.kill()
	}

	var (
		appPath string
		args    []string
		err     error
	)

	switch worker.shell {
	case "powershell":
		appPath, err = exec.LookPath("powershell.exe")
		if err != nil {
			fallback := `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`
			if info, serr := os.Stat(fallback); serr == nil && !info.IsDir() {
				appPath = fallback
			} else {
				return nil, fmt.Errorf("powershell.exe not found: %w", err)
			}
		}
		args = []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-Command", "-"}

	case "gitbash":
		appPath = DetectGitBash()
		if appPath == "" {
			return nil, errors.New("git bash not found")
		}
		args = []string{"--noprofile", "--norc", "-s"}

	default:
		return nil, fmt.Errorf("unknown warm shell %q", worker.shell)
	}

	envBlock, err := buildEnvBlock(nil, false)
	if err != nil {
		return nil, err
	}

	cmdLine := windows.ComposeCommandLine(append([]string{appPath}, args...))
	sp, err := spawnProcessWithJob(spawnSpec{
		appPath:   appPath,
		cmdLine:   cmdLine,
		cwd:       initialCwd,
		envBlock:  envBlock,
		sandbox:   false,
		wantStdin: true,
	})
	if err != nil {
		return nil, fmt.Errorf("spawn warm %s: %w", worker.shell, err)
	}

	p := &workerProc{
		job:       sp.job,
		pid:       int(sp.pid),
		command:   cmdLine,
		startedAt: time.Now(),
		procDone:  make(chan struct{}),
		inWrite:   sp.inWrite,
		outRead:   sp.outRead,
		errRead:   sp.errRead,
		outCh:     make(chan []byte, 64),
		errCh:     make(chan []byte, 64),
		outDone:   make(chan struct{}),
		errDone:   make(chan struct{}),
		lastCwd:   initialCwd,
		killCh:    make(chan struct{}),
	}
	p.exitCode.Store(-1)

	// Single owner goroutine for sp.proc: waits for exit, records exit code, closes handle.
	go func(procHandle windows.Handle) {
		defer close(p.procDone)
		defer func() { _ = windows.CloseHandle(procHandle) }()
		_, _ = windows.WaitForSingleObject(procHandle, windows.INFINITE)
		var code uint32
		if err := windows.GetExitCodeProcess(procHandle, &code); err == nil && code != 259 {
			p.exitCode.Store(int32(code))
		}
	}(sp.proc)

	go startStreamPump(p.outRead, p.outCh, p.outDone, &p.stop, p.killCh)
	go startStreamPump(p.errRead, p.errCh, p.errDone, &p.stop, p.killCh)

	// One-time initialization handshake (sets UTF-8 for PowerShell and verifies stream sync).
	if err := initWarmWorker(ctx, worker.shell, p); err != nil {
		p.kill()
		return nil, err
	}

	worker.stateMu.Lock()
	worker.cur = p
	worker.stateMu.Unlock()

	// Guard against Runner.Close() racing with startup.
	r.mu.Lock()
	closed := r.closed
	r.mu.Unlock()
	if closed {
		worker.detachIfSame(p)
		p.kill()
		return nil, errors.New("runner is closed")
	}

	return p, nil
}

func initWarmWorker(ctx context.Context, shell string, p *workerProc) error {
	tok := randomHexToken(8)
	var initCmd string
	switch shell {
	case "powershell":
		initCmd = fmt.Sprintf(
			"try { [Console]::InputEncoding = [System.Text.UTF8Encoding]::new($false) } catch {}; "+
				"try { [Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false) } catch {}; "+
				"$OutputEncoding = [System.Text.UTF8Encoding]::new($false); "+
				"[Console]::Error.WriteLine('__GOFASTSH_INIT_ERR_%s__'); "+
				"[Console]::Out.WriteLine('__GOFASTSH_INIT_OUT_%s__')\n",
			tok, tok,
		)
	case "gitbash":
		initCmd = fmt.Sprintf(
			"printf '__GOFASTSH_INIT_ERR_%s__\\n' >&2\nprintf '__GOFASTSH_INIT_OUT_%s__\\n'\n",
			tok, tok,
		)
	}

	if err := p.writeStdin([]byte(initCmd)); err != nil {
		return fmt.Errorf("init warm %s stdin: %w", shell, err)
	}

	outCol := newStreamCollector(fmt.Sprintf("__GOFASTSH_INIT_OUT_%s__", tok))
	errCol := newStreamCollector(fmt.Sprintf("__GOFASTSH_INIT_ERR_%s__", tok))
	outCh := p.outCh
	errCh := p.errCh

	for !(outCol.matched && errCol.matched) {
		if outCh == nil && errCh == nil {
			return fmt.Errorf("warm %s worker exited during initialization", shell)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case chunk, ok := <-outCh:
			if !ok {
				outCh = nil
				continue
			}
			if outCol.append(chunk) {
				outCh = nil
			}
		case chunk, ok := <-errCh:
			if !ok {
				errCh = nil
				continue
			}
			if errCol.append(chunk) {
				errCh = nil
			}
		}
	}
	return nil
}

func buildWarmPayload(shell, script, cwd string, env map[string]string, token string) string {
	switch shell {
	case "powershell":
		return buildPowerShellPayload(script, cwd, env, token)
	case "gitbash":
		return buildGitBashPayload(script, cwd, env, token)
	default:
		return ""
	}
}

func buildPowerShellPayload(script, cwd string, env map[string]string, token string) string {
	cwdB64 := base64.StdEncoding.EncodeToString([]byte(cwd))
	scriptB64 := base64.StdEncoding.EncodeToString([]byte(script))

	var envSet strings.Builder
	var envRestore strings.Builder
	if len(env) > 0 {
		keys := make([]string, 0, len(env))
		for k := range env {
			if k != "" {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			kb64 := base64.StdEncoding.EncodeToString([]byte(k))
			vb64 := base64.StdEncoding.EncodeToString([]byte(env[k]))
			fmt.Fprintf(&envSet,
				"$__k=[System.Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('%s')); "+
					"$__v=[System.Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('%s')); "+
					"$__envSaved[$__k]=[Environment]::GetEnvironmentVariable($__k,'Process'); "+
					"[Environment]::SetEnvironmentVariable($__k,$__v,'Process'); ",
				kb64, vb64,
			)
		}
		envRestore.WriteString("foreach ($__ek in $__envSaved.Keys) { [Environment]::SetEnvironmentVariable($__ek, $__envSaved[$__ek], 'Process') }")
	}

	var b strings.Builder
	b.WriteString("& { $Error.Clear(); $global:LASTEXITCODE = 0; $__st = @{ ok = $true; ec = 0 }; $__envSaved = @{}; try { ")
	fmt.Fprintf(&b, "Set-Location -LiteralPath ([System.Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('%s'))); ", cwdB64)
	if envSet.Len() > 0 {
		b.WriteString(envSet.String())
	}
	fmt.Fprintf(&b, "$__src = [System.Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('%s')); ", scriptB64)
	b.WriteString("$__sb = [scriptblock]::Create($__src + \"`n`$__st.ok = `$?\"); ")
	b.WriteString("& { & $__sb } | Out-Default; ")
	b.WriteString("if ($null -ne $global:LASTEXITCODE -and [int]$global:LASTEXITCODE -ne 0) { $__st.ec = [int]$global:LASTEXITCODE } elseif (-not $__st.ok) { $__st.ec = 1 } ")
	b.WriteString("} catch { [Console]::Error.WriteLine(($_ | Out-String).TrimEnd()); $__st.ec = 1 } ")
	if envRestore.Len() > 0 {
		b.WriteString("finally { ")
		b.WriteString(envRestore.String())
		b.WriteString(" } ")
	}
	fmt.Fprintf(&b, "; [Console]::Error.WriteLine('__GOFASTSH_ERR_DONE_%s__'); [Console]::Out.WriteLine(\"__GOFASTSH_DONE_%s__:$($__st.ec)\") }\n", token, token)
	return b.String()
}

func buildGitBashPayload(script, cwd string, env map[string]string, token string) string {
	normScript := strings.ReplaceAll(script, "\r\n", "\n")
	slashCwd := filepath.ToSlash(cwd)

	var envSet strings.Builder
	var envRestore strings.Builder
	if len(env) > 0 {
		keys := make([]string, 0, len(env))
		for k := range env {
			if isValidPosixEnvName(k) {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for i, k := range keys {
			fmt.Fprintf(&envSet,
				"if [ \"${%s+x}\" = x ]; then __gofastsh_had_%d=1; __gofastsh_old_%d=\"$%s\"; else __gofastsh_had_%d=0; fi\nexport %s=%s\n",
				k, i, i, k, i, k, bashSingleQuote(env[k]),
			)
			fmt.Fprintf(&envRestore,
				"if [ \"$__gofastsh_had_%d\" = 1 ]; then export %s=\"$__gofastsh_old_%d\"; else unset %s; fi\nunset __gofastsh_had_%d __gofastsh_old_%d\n",
				i, k, i, k, i, i,
			)
		}
	}

	var b strings.Builder
	b.WriteString("__gofastsh_run() {\n")
	fmt.Fprintf(&b, "cd %s || return 1\n", bashSingleQuote(slashCwd))
	if envSet.Len() > 0 {
		b.WriteString(envSet.String())
	}
	fmt.Fprintf(&b, "eval %s\n", bashSingleQuote(normScript))
	b.WriteString("}\n")
	b.WriteString("__gofastsh_run\n")
	b.WriteString("__gofastsh_ec=$?\n")
	if envRestore.Len() > 0 {
		b.WriteString(envRestore.String())
	}
	fmt.Fprintf(&b, "printf '__GOFASTSH_ERR_DONE_%s__\\n' >&2\n", token)
	fmt.Fprintf(&b, "printf '__GOFASTSH_DONE_%s__:%%d\\n' \"$__gofastsh_ec\"\n", token)
	return b.String()
}

func bashSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func isValidPosixEnvName(k string) bool {
	if k == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

func randomHexToken(numBytes int) string {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// --- Linear-time stream collector with 16 MiB capture cap and rolling sentinel detection ---

type streamCollector struct {
	prefix    []byte
	buf       []byte
	tail      []byte
	truncated bool
	matched   bool
	suffix    string
}

func newStreamCollector(prefix string) *streamCollector {
	return &streamCollector{
		prefix: []byte(prefix),
	}
}

func (c *streamCollector) append(chunk []byte) bool {
	if c.matched || len(chunk) == 0 {
		return c.matched
	}

	tailKeep := len(c.prefix) + 128

	if !c.truncated {
		prevLen := len(c.buf)
		c.buf = append(c.buf, chunk...)

		searchStart := prevLen - tailKeep
		if searchStart < 0 {
			searchStart = 0
		}
		if relIdx := bytes.Index(c.buf[searchStart:], c.prefix); relIdx >= 0 {
			absIdx := searchStart + relIdx
			afterPrefix := absIdx + len(c.prefix)
			if nlRel := bytes.IndexByte(c.buf[afterPrefix:], '\n'); nlRel >= 0 {
				rawSuffix := c.buf[afterPrefix : afterPrefix+nlRel]
				rawSuffix = bytes.TrimSuffix(rawSuffix, []byte{'\r'})
				c.suffix = string(rawSuffix)
				c.buf = c.buf[:absIdx]
				c.matched = true
				return true
			}
		}

		if len(c.buf) > maxStreamCaptureBytes {
			// Retain a small tail window so sentinel detection still succeeds beyond 16 MiB.
			if len(c.buf) > tailKeep {
				c.tail = append(c.tail[:0], c.buf[len(c.buf)-tailKeep:]...)
			} else {
				c.tail = append(c.tail[:0], c.buf...)
			}
			c.buf = c.buf[:maxStreamCaptureBytes]
			c.truncated = true
		}
		return false
	}

	// Already over 16 MiB capture cap: scan rolling tail only.
	c.tail = append(c.tail, chunk...)
	if idx := bytes.Index(c.tail, c.prefix); idx >= 0 {
		afterPrefix := idx + len(c.prefix)
		if nlRel := bytes.IndexByte(c.tail[afterPrefix:], '\n'); nlRel >= 0 {
			rawSuffix := c.tail[afterPrefix : afterPrefix+nlRel]
			rawSuffix = bytes.TrimSuffix(rawSuffix, []byte{'\r'})
			c.suffix = string(rawSuffix)
			c.matched = true
			return true
		}
	}
	if len(c.tail) > tailKeep*2 {
		c.tail = append(c.tail[:0], c.tail[len(c.tail)-tailKeep:]...)
	}
	return false
}
