//go:build windows

package winproc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/sys/windows"

	"gofastsh/internal/fence"
	"gofastsh/internal/types"
)

const (
	// PROC_THREAD_ATTRIBUTE_JOB_LIST attaches the created process to a Job Object
	// atomically at kernel creation time without CREATE_SUSPENDED + ResumeThread,
	// avoiding Process Hollowing AV false positives (e.g. Huorong GenInjector).
	procThreadAttributeJobList uintptr = 0x0002000D

	defaultExecTimeout        = 30 * time.Second
	defaultIdleDrain          = 150 * time.Millisecond
	hardIdleDrainCap          = 2 * time.Second
	maxStreamCaptureBytes     = 16 * 1024 * 1024 // 16 MiB per stream
	sandboxActiveProcessLimit = 32

	// Best-effort UI restrictions for sandboxed Job Objects (safe for console/pipe children).
	jobObjectUILimitReadClipboard    uint32 = 0x00000002
	jobObjectUILimitWriteClipboard   uint32 = 0x00000004
	jobObjectUILimitSystemParameters uint32 = 0x00000008
	jobObjectUILimitDisplaySettings  uint32 = 0x00000010
	jobObjectUILimitDesktop          uint32 = 0x00000040
	jobObjectUILimitExitWindows      uint32 = 0x00000080
)

type jobObjectBasicAccountingInformation struct {
	TotalUserTime             int64
	TotalKernelTime           int64
	ThisPeriodTotalUserTime   int64
	ThisPeriodTotalKernelTime int64
	TotalPageFaultCount       uint32
	TotalProcesses            uint32
	ActiveProcesses           uint32
	TotalTerminatedProcesses  uint32
}

type jobObjectBasicUIRestrictions struct {
	UIRestrictionsClass uint32
}

type detachedSession struct {
	mu        sync.Mutex
	closed    bool
	id        string
	pid       int
	command   string
	cwd       string
	startedAt time.Time
	job       windows.Handle
}

func (s *detachedSession) isAlive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.job == 0 {
		return false
	}
	return queryJobActiveProcesses(s.job) > 0
}

func (s *detachedSession) terminateAndClose() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.job == 0 {
		return nil
	}
	s.closed = true
	job := s.job
	s.job = 0
	termErr := windows.TerminateJobObject(job, 1)
	closeErr := windows.CloseHandle(job)
	if termErr != nil && !errors.Is(termErr, windows.ERROR_ACCESS_DENIED) {
		return termErr
	}
	return closeErr
}

// Runner implements types.ProcessRunner on Windows with AV-clean Job Object spawning,
// idle-drain orphan pipe cutoff, code-page decoding, and a Tier-1 persistent warm shell pool.
type Runner struct {
	mu       sync.Mutex
	closed   bool
	seq      atomic.Uint64
	detached map[string]*detachedSession

	// Tier-1 persistent warm shell workers (managed in pool.go).
	psWorker   *warmWorker
	bashWorker *warmWorker

	// Lazily created private Win32 desktop for AppContainer children (closed in Close).
	acDeskMu    sync.Mutex
	acDeskTried bool
	acDesk      *sandboxDesktop
}

var _ types.ProcessRunner = (*Runner)(nil)

// NewRunner constructs a new Windows ProcessRunner.
func NewRunner() *Runner {
	r := &Runner{
		detached: make(map[string]*detachedSession),
	}
	r.psWorker = newWarmWorker("warm-powershell", "warm_powershell", "powershell")
	r.bashWorker = newWarmWorker("warm-gitbash", "warm_gitbash", "gitbash")
	return r
}

// DecodeBytes implements types.ProcessRunner.
func (r *Runner) DecodeBytes(raw []byte, fallbackEnc string) (string, string) {
	return DecodeBytes(raw, fallbackEnc)
}

var (
	detectGitBashOnce sync.Once
	detectGitBashVal  string
)

// DetectGitBash locates Git Bash (bash.exe) without accidentally picking WSL System32\bash.exe.
// Results are cached once per process; PATH entries referencing Git are probed directly before
// falling back to a full exec.LookPath scan.
func DetectGitBash() string {
	detectGitBashOnce.Do(func() {
		detectGitBashVal = detectGitBashUncached()
	})
	return detectGitBashVal
}

func detectGitBashUncached() string {
	var selfExe string
	if exe, err := os.Executable(); err == nil && exe != "" {
		if abs, aerr := filepath.Abs(exe); aerr == nil {
			selfExe = filepath.Clean(abs)
		} else {
			selfExe = filepath.Clean(exe)
		}
	}
	tryPath := func(raw string) (string, bool) {
		abs, err := filepath.Abs(raw)
		if err != nil {
			return "", false
		}
		clean := filepath.Clean(abs)
		if selfExe != "" && strings.EqualFold(clean, selfExe) {
			return "", false
		}
		if info, err := os.Stat(clean); err == nil && !info.IsDir() {
			return clean, true
		}
		return "", false
	}

	// Fast pass: inspect PATH directories mentioning "git" directly (1-2 os.Stat calls vs 100+).
	if pathEnv := os.Getenv("PATH"); pathEnv != "" {
		for _, dir := range strings.Split(pathEnv, ";") {
			dir = strings.Trim(strings.TrimSpace(dir), `"`)
			if dir == "" || !strings.Contains(strings.ToLower(dir), "git") {
				continue
			}
			for _, cand := range []string{
				filepath.Join(dir, "..", "bin", "bash.exe"),
				filepath.Join(dir, "..", "usr", "bin", "bash.exe"),
				filepath.Join(dir, "bash.exe"),
			} {
				if hit, ok := tryPath(cand); ok {
					return hit
				}
			}
		}
	}

	var candidates []string
	candidates = append(candidates,
		`C:\Program Files\Git\bin\bash.exe`,
		`C:\Program Files\Git\usr\bin\bash.exe`,
		`D:\Git\bin\bash.exe`,
		`D:\Git\usr\bin\bash.exe`,
		`C:\Program Files (x86)\Git\bin\bash.exe`,
		`C:\Program Files (x86)\Git\usr\bin\bash.exe`,
	)

	if localAppData := os.Getenv("LOCALAPPDATA"); localAppData != "" {
		candidates = append(candidates,
			filepath.Join(localAppData, "Programs", "Git", "bin", "bash.exe"),
			filepath.Join(localAppData, "Programs", "Git", "usr", "bin", "bash.exe"),
		)
	}
	if userProfile := os.Getenv("USERPROFILE"); userProfile != "" {
		candidates = append(candidates,
			filepath.Join(userProfile, "scoop", "apps", "git", "current", "bin", "bash.exe"),
			filepath.Join(userProfile, "scoop", "apps", "git", "current", "usr", "bin", "bash.exe"),
		)
	}

	for _, raw := range candidates {
		if hit, ok := tryPath(raw); ok {
			return hit
		}
	}

	if gitPath, err := exec.LookPath("git"); err == nil && gitPath != "" {
		if abs, err := filepath.Abs(gitPath); err == nil {
			dir := filepath.Dir(abs)
			for _, cand := range []string{
				filepath.Join(dir, "..", "bin", "bash.exe"),
				filepath.Join(dir, "..", "usr", "bin", "bash.exe"),
				filepath.Join(dir, "bash.exe"),
			} {
				if hit, ok := tryPath(cand); ok {
					return hit
				}
			}
		}
	}
	return ""
}

var (
	gitBashBinDirsOnce sync.Once
	gitBashBinDirsVal  []string
)

// GitBashBinDirs returns Git for Windows's Unix utility directories (<Git>\mingw64\bin,
// <Git>\usr\bin) when Git Bash is installed, cached once per process.
func GitBashBinDirs() []string {
	gitBashBinDirsOnce.Do(func() {
		bashPath := DetectGitBash()
		if bashPath == "" {
			return
		}
		// DetectGitBash returns <Git>\bin\bash.exe or <Git>\usr\bin\bash.exe.
		dir := filepath.Dir(bashPath)
		gitRoot := filepath.Dir(dir)
		if strings.EqualFold(filepath.Base(dir), "bin") && strings.EqualFold(filepath.Base(gitRoot), "usr") {
			gitRoot = filepath.Dir(gitRoot)
		}
		candidates := []string{
			filepath.Join(gitRoot, "mingw64", "bin"),
			filepath.Join(gitRoot, "usr", "bin"),
		}
		for _, c := range candidates {
			if info, err := os.Stat(c); err == nil && info.IsDir() {
				gitBashBinDirsVal = append(gitBashBinDirsVal, filepath.Clean(c))
			}
		}
	})
	return gitBashBinDirsVal
}

// AugmentWindowsPath inserts Git Bash's Unix bin directories (mingw64\bin, usr\bin)
// immediately before Windows\System32 so GNU tools (ls, sed, awk, rm, find, sort, etc.)
// are always discoverable and beat incompatible System32\find.exe / sort.exe, while
// preserving user tools earlier in PATH.
func AugmentWindowsPath(pathVal string) string {
	extra := GitBashBinDirs()
	if len(extra) == 0 {
		return pathVal
	}

	existing := splitSearchPath(pathVal)
	seen := make(map[string]bool, len(existing)+len(extra))
	for _, d := range existing {
		seen[strings.ToLower(filepath.Clean(d))] = true
	}

	var missing []string
	for _, d := range extra {
		key := strings.ToLower(filepath.Clean(d))
		if !seen[key] {
			seen[key] = true
			missing = append(missing, d)
		}
	}
	if len(missing) == 0 {
		return pathVal
	}

	sysIdx := -1
	for i, d := range existing {
		lower := strings.ToLower(filepath.Clean(d))
		if strings.HasSuffix(lower, `\windows\system32`) || strings.HasSuffix(lower, `\winnt\system32`) {
			sysIdx = i
			break
		}
	}

	out := make([]string, 0, len(existing)+len(missing))
	if sysIdx >= 0 {
		out = append(out, existing[:sysIdx]...)
		out = append(out, missing...)
		out = append(out, existing[sysIdx:]...)
	} else {
		out = append(out, existing...)
		out = append(out, missing...)
	}
	return strings.Join(out, ";")
}

// ExecExternal executes an external Windows process directly (Tier-2) inside a dedicated Job Object
// with idle-drain pipe stall protection, stdin piping, live streaming, shebang support, and encoding fallback.
func (r *Runner) ExecExternal(ctx context.Context, name string, args []string, opts types.RunOptions) types.RunResult {
	start := time.Now()
	if ctx == nil {
		ctx = context.Background()
	}

	res := types.RunResult{
		Command: formatDisplayCommand(name, args),
		Tier:    "tier2_exec",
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

	// Enforce optional --root directory containment.
	resolvedCwd, err := resolveAndCheckCwd(opts.Root, opts.Cwd)
	if err != nil {
		res.ExitCode = 1
		res.Error = err.Error()
		res.DurationMs = elapsedMs(start)
		return res
	}

	searchPath := effectiveSearchPath(opts.Env, opts.Sandbox)
	appPath, cmdLine, err := resolveExecutableAndCmdLine(name, args, resolvedCwd, searchPath)
	if err != nil {
		res.ExitCode = 127
		res.Error = err.Error()
		res.DurationMs = elapsedMs(start)
		return res
	}

	var (
		acCfg          *appContainerConfig
		sandboxTempDir string
	)
	if opts.Sandbox {
		var acErr error
		acCfg, acErr = prepareAppContainer(opts.Root, resolvedCwd, opts.SandboxAllowNet)
		if acErr != nil {
			fmt.Fprintf(os.Stderr, "[gofastsh sandbox] AppContainer unavailable (%v), falling back to restricted Job+Env\n", acErr)
		} else if acCfg != nil {
			sandboxTempDir = acCfg.tempDir
			acCfg.desktopName = r.ensureSandboxDesktop(acCfg.sid)
		}
	}

	envBlock, err := buildEnvBlockWithTemp(opts.Env, opts.Sandbox, sandboxTempDir)
	if err != nil {
		res.ExitCode = 1
		res.Error = fmt.Sprintf("build environment: %v", err)
		res.DurationMs = elapsedMs(start)
		return res
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultExecTimeout
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := execCtx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			res.TimedOut = true
			res.ExitCode = 124
		} else {
			res.ExitCode = 130
		}
		res.Error = err.Error()
		res.DurationMs = elapsedMs(start)
		return res
	}

	// Configure child stdin:
	// - nil: bind NUL (never hangs on console reads).
	// - *os.File (non-sandbox): duplicate inheritable OS handle directly so parent pipes/files
	//   are read lazily by the child without eager Go goroutine stealing across sequential commands.
	// - Any other io.Reader (mvdan/sh pipeline, heredoc, buffer, or sandbox): pump via anonymous pipe.
	var (
		stdinHandle windows.Handle
		wantStdin   bool
		pumpStdin   io.Reader
	)
	if opts.Stdin != nil {
		if !opts.Sandbox {
			if f, ok := opts.Stdin.(*os.File); ok {
				if dup, derr := duplicateInheritableHandle(windows.Handle(f.Fd())); derr == nil {
					stdinHandle = dup
				}
			}
		}
		if stdinHandle == 0 {
			wantStdin = true
			pumpStdin = opts.Stdin
		}
	}

	sp, err := spawnProcessWithJob(spawnSpec{
		appPath:      appPath,
		cmdLine:      cmdLine,
		cwd:          resolvedCwd,
		envBlock:     envBlock,
		sandbox:      opts.Sandbox,
		appContainer: acCfg,
		wantStdin:    wantStdin,
		stdinHandle:  stdinHandle,
	})
	if err != nil {
		res.ExitCode = 1
		res.Error = err.Error()
		res.DurationMs = elapsedMs(start)
		return res
	}
	if opts.OnStartPID != nil && sp.pid != 0 {
		opts.OnStartPID(int(sp.pid))
	}

	// Wrap sp.inWrite in *os.File so Go's internal fdmu coordinates concurrent Close()
	// and Write(), preventing Win32 handle-reuse races between pumpStdin and main exit.
	var inFile *os.File
	if sp.inWrite != 0 && sp.inWrite != windows.InvalidHandle {
		inFile = os.NewFile(uintptr(sp.inWrite), "child-stdin")
		sp.inWrite = 0
	}
	var closeStdinOnce sync.Once
	closeStdin := func() {
		closeStdinOnce.Do(func() {
			if inFile != nil {
				_ = inFile.Close()
			}
		})
	}
	if pumpStdin != nil && inFile != nil {
		go func() {
			defer closeStdin()
			buf := make([]byte, 32*1024)
			for {
				n, rerr := pumpStdin.Read(buf)
				if n > 0 {
					if _, werr := inFile.Write(buf[:n]); werr != nil {
						return
					}
				}
				if rerr != nil {
					return
				}
			}
		}()
	}

	var brokenPipe atomic.Bool
	onOutWriteErr := func() {
		if brokenPipe.CompareAndSwap(false, true) {
			cancel()
		}
	}

	captureBuf := opts.Stdout == nil || opts.MaxOutput >= 0
	outReader := startPipeReader(sp.outRead, opts.Stdout, opts.FallbackEnc, captureBuf, onOutWriteErr)
	errCaptureBuf := opts.Stderr == nil || opts.MaxOutput >= 0
	errReader := startPipeReader(sp.errRead, opts.Stderr, opts.FallbackEnc, errCaptureBuf, nil)

	waitDone := make(chan struct{})
	go func() {
		_, _ = windows.WaitForSingleObject(sp.proc, windows.INFINITE)
		close(waitDone)
	}()

	select {
	case <-execCtx.Done():
		closeStdin()
		isBrokenPipe := brokenPipe.Load() && ctx.Err() == nil
		isTimeout := errors.Is(execCtx.Err(), context.DeadlineExceeded)
		termCode := uint32(130)
		if isBrokenPipe {
			termCode = 141 // 128 + SIGPIPE(13)
		} else if isTimeout {
			termCode = 124
		}
		_ = windows.TerminateJobObject(sp.job, termCode)
		select {
		case <-waitDone:
		case <-time.After(2 * time.Second):
		}
		outReader.cancelAndClose()
		errReader.cancelAndClose()
		_ = windows.CloseHandle(sp.proc)
		_ = windows.CloseHandle(sp.job)

		finalizeOutputs(&res, outReader, errReader, opts)
		res.Truncated = outReader.truncated || errReader.truncated
		switch {
		case isBrokenPipe:
			res.ExitCode = 141
		case isTimeout:
			res.TimedOut = true
			res.ExitCode = 124
			res.Error = execCtx.Err().Error()
		default:
			res.ExitCode = 130
			res.Error = execCtx.Err().Error()
		}
		res.DurationMs = elapsedMs(start)
		return res

	case <-waitDone:
		closeStdin()
		var exitCode uint32
		_ = windows.GetExitCodeProcess(sp.proc, &exitCode)
		_ = windows.CloseHandle(sp.proc)
		procExitAt := time.Now()

		idleDrain := opts.IdleDrain
		if idleDrain <= 0 {
			idleDrain = defaultIdleDrain
		}
		hardCap := hardIdleDrainCap
		if idleDrain*2 > hardCap {
			hardCap = idleDrain * 2
		}

		detached, drainAborted := waitPipeDrain(execCtx, outReader, errReader, procExitAt, idleDrain, hardCap)
		if drainAborted {
			isTimeout := errors.Is(execCtx.Err(), context.DeadlineExceeded)
			termCode := uint32(130)
			if isTimeout {
				termCode = 124
			}
			_ = windows.TerminateJobObject(sp.job, termCode)
			outReader.cancelAndClose()
			errReader.cancelAndClose()
			_ = windows.CloseHandle(sp.job)

			finalizeOutputs(&res, outReader, errReader, opts)
			res.Truncated = outReader.truncated || errReader.truncated
			if isTimeout {
				res.TimedOut = true
				res.ExitCode = 124
			} else {
				res.ExitCode = 130
			}
			res.Error = execCtx.Err().Error()
			res.DurationMs = elapsedMs(start)
			return res
		}

		outReader.cancelAndClose()
		errReader.cancelAndClose()

		if detached {
			r.trackDetachedSession(sp.job, int(sp.pid), res.Command, resolvedCwd)
			res.DetachedPipe = true
			res.DetachedPID = int(sp.pid)
		} else {
			_ = windows.CloseHandle(sp.job)
		}

		finalizeOutputs(&res, outReader, errReader, opts)
		res.Truncated = outReader.truncated || errReader.truncated
		res.ExitCode = int(exitCode)
		res.DurationMs = elapsedMs(start)
		return res
	}
}

func duplicateInheritableHandle(src windows.Handle) (windows.Handle, error) {
	if src == 0 || src == windows.InvalidHandle {
		return 0, errors.New("invalid handle")
	}
	cur := windows.CurrentProcess()
	var dup windows.Handle
	if err := windows.DuplicateHandle(cur, src, cur, &dup, 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
		return 0, err
	}
	return dup, nil
}

func finalizeOutputs(res *types.RunResult, outR, errR *pipeStreamReader, opts types.RunOptions) {
	if opts.Stdout == nil {
		outStr, outEnc := DecodeBytes(outR.buf, opts.FallbackEnc)
		res.Stdout = outStr
		if outEnc != "" && outEnc != "utf-8" {
			res.EncodingFallback = outEnc
		}
	} else if outR.usedEnc != "" && outR.usedEnc != "utf-8" {
		res.EncodingFallback = outR.usedEnc
	}
	if opts.Stderr == nil {
		errStr, errEnc := DecodeBytes(errR.buf, opts.FallbackEnc)
		res.Stderr = errStr
		if res.EncodingFallback == "" && errEnc != "" && errEnc != "utf-8" {
			res.EncodingFallback = errEnc
		}
	} else if res.EncodingFallback == "" && errR.usedEnc != "" && errR.usedEnc != "utf-8" {
		res.EncodingFallback = errR.usedEnc
	}
}

// ListSessions returns all active warm shell workers and tracked detached child sessions.
func (r *Runner) ListSessions() []types.SessionInfo {
	var sessions []types.SessionInfo

	if info, ok := r.psWorker.sessionInfo(); ok {
		sessions = append(sessions, info)
	}
	if info, ok := r.bashWorker.sessionInfo(); ok {
		sessions = append(sessions, info)
	}

	r.mu.Lock()
	detachedCopy := make([]*detachedSession, 0, len(r.detached))
	for _, s := range r.detached {
		detachedCopy = append(detachedCopy, s)
	}
	r.mu.Unlock()

	for _, s := range detachedCopy {
		alive := s.isAlive()
		sessions = append(sessions, types.SessionInfo{
			ID:        s.id,
			Kind:      "detached_child",
			PID:       s.pid,
			Command:   s.command,
			Cwd:       s.cwd,
			StartedAt: s.startedAt,
			Alive:     alive,
		})
	}

	sort.Slice(sessions, func(i, j int) bool {
		if !sessions[i].StartedAt.Equal(sessions[j].StartedAt) {
			return sessions[i].StartedAt.Before(sessions[j].StartedAt)
		}
		return sessions[i].ID < sessions[j].ID
	})
	return sessions
}

// KillSession terminates the specified warm worker or detached child Job Object tree cleanly.
func (r *Runner) KillSession(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("empty session id")
	}

	if id == r.psWorker.id {
		if r.psWorker.kill() {
			return nil
		}
		return fmt.Errorf("session %q not active", id)
	}
	if id == r.bashWorker.id {
		if r.bashWorker.kill() {
			return nil
		}
		return fmt.Errorf("session %q not active", id)
	}

	r.mu.Lock()
	sess, ok := r.detached[id]
	if ok {
		delete(r.detached, id)
	}
	r.mu.Unlock()

	if !ok {
		return fmt.Errorf("session %q not found", id)
	}

	return sess.terminateAndClose()
}

// Close shuts down all warm shell workers and terminates all tracked detached child Job Objects.
func (r *Runner) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	toKill := make([]*detachedSession, 0, len(r.detached))
	for id, s := range r.detached {
		toKill = append(toKill, s)
		delete(r.detached, id)
	}
	r.mu.Unlock()

	r.psWorker.kill()
	r.bashWorker.kill()

	var firstErr error
	for _, s := range toKill {
		if err := s.terminateAndClose(); err != nil && firstErr == nil {
			firstErr = err
		}
	}

	r.acDeskMu.Lock()
	if r.acDesk != nil {
		r.acDesk.close()
		r.acDesk = nil
	}
	r.acDeskMu.Unlock()

	return firstErr
}

func (r *Runner) ensureSandboxDesktop(acSid *windows.SID) string {
	r.acDeskMu.Lock()
	defer r.acDeskMu.Unlock()

	if r.acDesk != nil {
		return r.acDesk.fullName
	}
	if r.acDeskTried {
		return ""
	}
	r.acDeskTried = true

	desk, err := createSandboxDesktop(acSid, r.seq.Add(1))
	if err != nil {
		return ""
	}

	r.mu.Lock()
	closed := r.closed
	r.mu.Unlock()
	if closed {
		desk.close()
		return ""
	}

	r.acDesk = desk
	return desk.fullName
}

func (r *Runner) trackDetachedSession(job windows.Handle, pid int, command, cwd string) string {
	seq := r.seq.Add(1)
	id := fmt.Sprintf("detached-%d-%d", pid, seq)

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		_ = windows.TerminateJobObject(job, 1)
		_ = windows.CloseHandle(job)
		return ""
	}
	r.detached[id] = &detachedSession{
		id:        id,
		pid:       pid,
		command:   command,
		cwd:       cwd,
		startedAt: time.Now(),
		job:       job,
	}
	r.mu.Unlock()
	return id
}

func queryJobActiveProcesses(job windows.Handle) uint32 {
	if job == 0 {
		return 0
	}
	var info jobObjectBasicAccountingInformation
	err := windows.QueryInformationJobObject(
		job,
		windows.JobObjectBasicAccountingInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
		nil,
	)
	if err != nil {
		return 0
	}
	return info.ActiveProcesses
}

// --- AV-clean Win32 Job Object spawner ---

type spawnSpec struct {
	appPath      string
	cmdLine      string
	cwd          string
	envBlock     *uint16
	sandbox      bool
	appContainer *appContainerConfig
	wantStdin    bool
	stdinHandle  windows.Handle // Optional pre-duplicated inheritable stdin handle (owned/closed by spawnProcessWithJob)
}

type spawnedProcess struct {
	job                windows.Handle
	proc               windows.Handle
	pid                uint32
	inWrite            windows.Handle
	outRead            windows.Handle
	errRead            windows.Handle
	appContainerActive bool
}

func createManagedJobObject(sandbox bool) (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("CreateJobObject: %w", err)
	}

	var ext windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	ext.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if sandbox {
		ext.BasicLimitInformation.LimitFlags |= windows.JOB_OBJECT_LIMIT_ACTIVE_PROCESS |
			windows.JOB_OBJECT_LIMIT_DIE_ON_UNHANDLED_EXCEPTION
		ext.BasicLimitInformation.ActiveProcessLimit = sandboxActiveProcessLimit
	}

	_, err = windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&ext)),
		uint32(unsafe.Sizeof(ext)),
	)
	if err != nil && sandbox {
		// Degrade gracefully if a parent job restricts nested ActiveProcessLimit.
		ext = windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
		ext.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
		_, err = windows.SetInformationJobObject(
			job,
			windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&ext)),
			uint32(unsafe.Sizeof(ext)),
		)
	}
	if err != nil {
		_ = windows.CloseHandle(job)
		return 0, fmt.Errorf("SetInformationJobObject: %w", err)
	}

	if sandbox {
		ui := jobObjectBasicUIRestrictions{
			UIRestrictionsClass: jobObjectUILimitReadClipboard |
				jobObjectUILimitWriteClipboard |
				jobObjectUILimitSystemParameters |
				jobObjectUILimitDisplaySettings |
				jobObjectUILimitDesktop |
				jobObjectUILimitExitWindows,
		}
		_, _ = windows.SetInformationJobObject(
			job,
			windows.JobObjectBasicUIRestrictions,
			uintptr(unsafe.Pointer(&ui)),
			uint32(unsafe.Sizeof(ui)),
		)
	}

	return job, nil
}

func spawnProcessWithJob(spec spawnSpec) (*spawnedProcess, error) {
	job, err := createManagedJobObject(spec.sandbox)
	if err != nil {
		if spec.stdinHandle != 0 && spec.stdinHandle != windows.InvalidHandle {
			_ = windows.CloseHandle(spec.stdinHandle)
		}
		return nil, err
	}

	var (
		inRead, inWrite   windows.Handle
		outRead, outWrite windows.Handle
		errRead, errWrite windows.Handle
	)
	if spec.stdinHandle != 0 && spec.stdinHandle != windows.InvalidHandle {
		inRead = spec.stdinHandle
	}

	cleanupAll := func() {
		for _, h := range []windows.Handle{inRead, inWrite, outRead, outWrite, errRead, errWrite, job} {
			if h != 0 && h != windows.InvalidHandle {
				_ = windows.CloseHandle(h)
			}
		}
	}

	// Create anonymous pipes with non-inheritable handles by default (sa == nil),
	// then selectively mark ONLY the child-side handles as inheritable.
	if err := windows.CreatePipe(&outRead, &outWrite, nil, 0); err != nil {
		cleanupAll()
		return nil, fmt.Errorf("CreatePipe stdout: %w", err)
	}
	if err := windows.SetHandleInformation(outWrite, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
		cleanupAll()
		return nil, fmt.Errorf("SetHandleInformation stdout: %w", err)
	}

	if err := windows.CreatePipe(&errRead, &errWrite, nil, 0); err != nil {
		cleanupAll()
		return nil, fmt.Errorf("CreatePipe stderr: %w", err)
	}
	if err := windows.SetHandleInformation(errWrite, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
		cleanupAll()
		return nil, fmt.Errorf("SetHandleInformation stderr: %w", err)
	}

	if inRead != 0 {
		// Caller passed an already-duplicated inheritable stdin handle; ensure inherit flag is set.
		_ = windows.SetHandleInformation(inRead, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT)
	} else if spec.wantStdin {
		if err := windows.CreatePipe(&inRead, &inWrite, nil, 0); err != nil {
			cleanupAll()
			return nil, fmt.Errorf("CreatePipe stdin: %w", err)
		}
		if err := windows.SetHandleInformation(inRead, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
			cleanupAll()
			return nil, fmt.Errorf("SetHandleInformation stdin: %w", err)
		}
	} else {
		nulPtr, err := windows.UTF16PtrFromString("NUL")
		if err != nil {
			cleanupAll()
			return nil, err
		}
		inRead, err = windows.CreateFile(
			nulPtr,
			windows.GENERIC_READ,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
			nil,
			windows.OPEN_EXISTING,
			windows.FILE_ATTRIBUTE_NORMAL,
			0,
		)
		if err != nil {
			cleanupAll()
			return nil, fmt.Errorf("CreateFile NUL: %w", err)
		}
		if err := windows.SetHandleInformation(inRead, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
			cleanupAll()
			return nil, fmt.Errorf("SetHandleInformation stdin: %w", err)
		}
	}

	appPtr, err := windows.UTF16PtrFromString(spec.appPath)
	if err != nil {
		cleanupAll()
		return nil, err
	}
	cwdPtr, err := windows.UTF16PtrFromString(spec.cwd)
	if err != nil {
		cleanupAll()
		return nil, err
	}

	inheritList := []windows.Handle{inRead, outWrite, errWrite}
	jobHandles := []windows.Handle{job}

	creationFlags := uint32(windows.EXTENDED_STARTUPINFO_PRESENT |
		windows.CREATE_UNICODE_ENVIRONMENT |
		windows.CREATE_NO_WINDOW)

	var pi windows.ProcessInformation
	spawned := false
	appContainerActive := false

	// When sandbox AppContainer config is prepared, try launching directly inside the Windows
	// kernel AppContainer using PROC_THREAD_ATTRIBUTE_HANDLE_LIST + JOB_LIST + SECURITY_CAPABILITIES.
	// Still ZERO CREATE_SUSPENDED / ResumeThread.
	if spec.appContainer != nil {
		acErr := spawnProcessInAppContainer(
			appPtr,
			spec.cmdLine,
			cwdPtr,
			spec.envBlock,
			creationFlags,
			inRead,
			outWrite,
			errWrite,
			inheritList,
			jobHandles,
			job,
			spec.appContainer,
			&pi,
		)
		if acErr == nil {
			spawned = true
			appContainerActive = true
		} else if !shouldFallbackFromAppContainer(acErr) {
			cleanupAll()
			return nil, fmt.Errorf("CreateProcess %q: %w", spec.appPath, acErr)
		} else {
			fmt.Fprintf(os.Stderr, "[gofastsh sandbox] AppContainer unavailable (%v), falling back to restricted Job+Env\n", acErr)
		}
	}

	// Primary AV-clean path (also used as graceful fallback if AppContainer launch failed):
	// attach Job Object at creation time via PROC_THREAD_ATTRIBUTE_JOB_LIST
	// AND restrict inherited handles via PROC_THREAD_ATTRIBUTE_HANDLE_LIST.
	// NEVER uses CREATE_SUSPENDED + ResumeThread.
	var primaryErr error
	if !spawned {
		if attrList, err := windows.NewProcThreadAttributeList(2); err == nil {
			err1 := attrList.Update(
				windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST,
				unsafe.Pointer(&inheritList[0]),
				uintptr(len(inheritList))*unsafe.Sizeof(inheritList[0]),
			)
			err2 := attrList.Update(
				procThreadAttributeJobList,
				unsafe.Pointer(&jobHandles[0]),
				unsafe.Sizeof(jobHandles[0]),
			)
			if err1 == nil && err2 == nil {
				cmdPtr, ptrErr := windows.UTF16PtrFromString(spec.cmdLine)
				if ptrErr == nil {
					var siEx windows.StartupInfoEx
					siEx.StartupInfo.Cb = uint32(unsafe.Sizeof(siEx))
					siEx.StartupInfo.Flags = windows.STARTF_USESTDHANDLES
					siEx.StartupInfo.StdInput = inRead
					siEx.StartupInfo.StdOutput = outWrite
					siEx.StartupInfo.StdErr = errWrite
					siEx.ProcThreadAttributeList = attrList.List()

					primaryErr = windows.CreateProcess(
						appPtr,
						cmdPtr,
						nil,
						nil,
						true,
						creationFlags,
						spec.envBlock,
						cwdPtr,
						&siEx.StartupInfo,
						&pi,
					)
					if primaryErr == nil {
						spawned = true
					}
				} else {
					primaryErr = ptrErr
				}
			} else if err1 != nil {
				primaryErr = err1
			} else {
				primaryErr = err2
			}
			runtime.KeepAlive(inheritList)
			runtime.KeepAlive(jobHandles)
			attrList.Delete()
		} else {
			primaryErr = err
		}
	}

	// Safe fallback for older Windows environments where PROC_THREAD_ATTRIBUTE_JOB_LIST
	// is unsupported: spawn WITHOUT CREATE_SUSPENDED and assign immediately via AssignProcessToJobObject.
	if !spawned && shouldFallbackFromJobList(primaryErr) {
		var fallbackErr error
		if attrList, err := windows.NewProcThreadAttributeList(1); err == nil {
			err1 := attrList.Update(
				windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST,
				unsafe.Pointer(&inheritList[0]),
				uintptr(len(inheritList))*unsafe.Sizeof(inheritList[0]),
			)
			if err1 == nil {
				cmdPtr, ptrErr := windows.UTF16PtrFromString(spec.cmdLine)
				if ptrErr == nil {
					var siEx windows.StartupInfoEx
					siEx.StartupInfo.Cb = uint32(unsafe.Sizeof(siEx))
					siEx.StartupInfo.Flags = windows.STARTF_USESTDHANDLES
					siEx.StartupInfo.StdInput = inRead
					siEx.StartupInfo.StdOutput = outWrite
					siEx.StartupInfo.StdErr = errWrite
					siEx.ProcThreadAttributeList = attrList.List()

					fallbackErr = windows.CreateProcess(
						appPtr,
						cmdPtr,
						nil,
						nil,
						true,
						creationFlags,
						spec.envBlock,
						cwdPtr,
						&siEx.StartupInfo,
						&pi,
					)
					if fallbackErr == nil {
						if assignErr := windows.AssignProcessToJobObject(job, pi.Process); assignErr != nil && spec.sandbox {
							_ = windows.TerminateProcess(pi.Process, 1)
							_ = windows.CloseHandle(pi.Process)
							_ = windows.CloseHandle(pi.Thread)
							fallbackErr = fmt.Errorf("AssignProcessToJobObject (sandbox): %w", assignErr)
						} else {
							spawned = true
						}
					}
				} else {
					fallbackErr = ptrErr
				}
			} else {
				fallbackErr = err1
			}
			runtime.KeepAlive(inheritList)
			attrList.Delete()
		} else {
			fallbackErr = err
		}
		if !spawned && fallbackErr != nil {
			primaryErr = fallbackErr
		}
	}

	if !spawned {
		cleanupAll()
		return nil, fmt.Errorf("CreateProcess %q: %w", spec.appPath, primaryErr)
	}

	// Close child-side pipe handles and thread handle in the parent immediately.
	_ = windows.CloseHandle(inRead)
	_ = windows.CloseHandle(outWrite)
	_ = windows.CloseHandle(errWrite)
	_ = windows.CloseHandle(pi.Thread)

	return &spawnedProcess{
		job:                job,
		proc:               pi.Process,
		pid:                pi.ProcessId,
		inWrite:            inWrite,
		outRead:            outRead,
		errRead:            errRead,
		appContainerActive: appContainerActive,
	}, nil
}

func spawnProcessInAppContainer(
	appPtr *uint16,
	cmdLine string,
	cwdPtr *uint16,
	envBlock *uint16,
	creationFlags uint32,
	inRead, outWrite, errWrite windows.Handle,
	inheritList []windows.Handle,
	jobHandles []windows.Handle,
	job windows.Handle,
	cfg *appContainerConfig,
	pi *windows.ProcessInformation,
) error {
	var pinner runtime.Pinner
	defer pinner.Unpin()

	secCaps := securityCapabilities{
		AppContainerSid: cfg.sid,
	}
	pinner.Pin(cfg.sid)

	var caps []sidAndAttributes
	if len(cfg.capabilities) > 0 {
		caps = make([]sidAndAttributes, len(cfg.capabilities))
		for i, capSid := range cfg.capabilities {
			pinner.Pin(capSid)
			caps[i] = sidAndAttributes{
				Sid:        capSid,
				Attributes: windows.SE_GROUP_ENABLED,
			}
		}
		pinner.Pin(&caps[0])
		secCaps.Capabilities = &caps[0]
		secCaps.CapabilityCount = uint32(len(caps))
	}

	pinner.Pin(&secCaps)
	pinner.Pin(&inheritList[0])
	pinner.Pin(&jobHandles[0])

	var deskPtr *uint16
	if cfg.desktopName != "" {
		if p, err := windows.UTF16PtrFromString(cfg.desktopName); err == nil {
			deskPtr = p
			pinner.Pin(deskPtr)
		}
	}

	// Primary AppContainer path: 3 attributes in a single atomic CreateProcess call:
	// HANDLE_LIST + JOB_LIST + SECURITY_CAPABILITIES.
	var primaryErr error
	if attrList, err := windows.NewProcThreadAttributeList(3); err == nil {
		err1 := attrList.Update(
			windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST,
			unsafe.Pointer(&inheritList[0]),
			uintptr(len(inheritList))*unsafe.Sizeof(inheritList[0]),
		)
		err2 := attrList.Update(
			procThreadAttributeJobList,
			unsafe.Pointer(&jobHandles[0]),
			unsafe.Sizeof(jobHandles[0]),
		)
		err3 := attrList.Update(
			procThreadAttributeSecurityCapabilities,
			unsafe.Pointer(&secCaps),
			unsafe.Sizeof(secCaps),
		)
		if err1 == nil && err2 == nil && err3 == nil {
			cmdPtr, ptrErr := windows.UTF16PtrFromString(cmdLine)
			if ptrErr == nil {
				var siEx windows.StartupInfoEx
				siEx.StartupInfo.Cb = uint32(unsafe.Sizeof(siEx))
				siEx.StartupInfo.Desktop = deskPtr
				siEx.StartupInfo.Flags = windows.STARTF_USESTDHANDLES
				siEx.StartupInfo.StdInput = inRead
				siEx.StartupInfo.StdOutput = outWrite
				siEx.StartupInfo.StdErr = errWrite
				siEx.ProcThreadAttributeList = attrList.List()

				primaryErr = windows.CreateProcess(
					appPtr,
					cmdPtr,
					nil,
					nil,
					true,
					creationFlags,
					envBlock,
					cwdPtr,
					&siEx.StartupInfo,
					pi,
				)
			} else {
				primaryErr = ptrErr
			}
		} else if err1 != nil {
			primaryErr = err1
		} else if err2 != nil {
			primaryErr = err2
		} else {
			primaryErr = err3
		}
		runtime.KeepAlive(inheritList)
		runtime.KeepAlive(jobHandles)
		runtime.KeepAlive(caps)
		runtime.KeepAlive(&secCaps)
		runtime.KeepAlive(deskPtr)
		attrList.Delete()
	} else {
		primaryErr = err
	}

	if primaryErr == nil {
		return nil
	}

	// Compatibility retry inside AppContainer without JOB_LIST attribute (older Windows builds):
	// HANDLE_LIST + SECURITY_CAPABILITIES, then immediate AssignProcessToJobObject (still no CREATE_SUSPENDED).
	if shouldFallbackFromJobList(primaryErr) {
		var fallbackErr error
		if attrList, err := windows.NewProcThreadAttributeList(2); err == nil {
			err1 := attrList.Update(
				windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST,
				unsafe.Pointer(&inheritList[0]),
				uintptr(len(inheritList))*unsafe.Sizeof(inheritList[0]),
			)
			err2 := attrList.Update(
				procThreadAttributeSecurityCapabilities,
				unsafe.Pointer(&secCaps),
				unsafe.Sizeof(secCaps),
			)
			if err1 == nil && err2 == nil {
				cmdPtr, ptrErr := windows.UTF16PtrFromString(cmdLine)
				if ptrErr == nil {
					var siEx windows.StartupInfoEx
					siEx.StartupInfo.Cb = uint32(unsafe.Sizeof(siEx))
					siEx.StartupInfo.Desktop = deskPtr
					siEx.StartupInfo.Flags = windows.STARTF_USESTDHANDLES
					siEx.StartupInfo.StdInput = inRead
					siEx.StartupInfo.StdOutput = outWrite
					siEx.StartupInfo.StdErr = errWrite
					siEx.ProcThreadAttributeList = attrList.List()

					fallbackErr = windows.CreateProcess(
						appPtr,
						cmdPtr,
						nil,
						nil,
						true,
						creationFlags,
						envBlock,
						cwdPtr,
						&siEx.StartupInfo,
						pi,
					)
					if fallbackErr == nil {
						_ = windows.AssignProcessToJobObject(job, pi.Process)
					}
				} else {
					fallbackErr = ptrErr
				}
			} else if err1 != nil {
				fallbackErr = err1
			} else {
				fallbackErr = err2
			}
			runtime.KeepAlive(inheritList)
			runtime.KeepAlive(caps)
			runtime.KeepAlive(&secCaps)
			runtime.KeepAlive(deskPtr)
			attrList.Delete()
		} else {
			fallbackErr = err
		}
		if fallbackErr == nil {
			return nil
		}
		primaryErr = fallbackErr
	}

	return primaryErr
}

func shouldFallbackFromJobList(err error) bool {
	if err == nil {
		return false
	}
	// Do not retry if the executable/path/permissions themselves are invalid.
	switch {
	case errors.Is(err, windows.ERROR_FILE_NOT_FOUND),
		errors.Is(err, windows.ERROR_PATH_NOT_FOUND),
		errors.Is(err, windows.ERROR_ACCESS_DENIED),
		errors.Is(err, windows.ERROR_DIRECTORY),
		errors.Is(err, windows.ERROR_BAD_EXE_FORMAT),
		errors.Is(err, windows.ERROR_ELEVATION_REQUIRED):
		return false
	default:
		return true
	}
}

// --- Pipe reader with CancelIoEx and 16 MiB cap ---

type pipeStreamReader struct {
	h           windows.Handle
	stream      io.Writer
	fallbackEnc string
	captureBuf  bool
	onWriteErr  func()
	streamDead  bool
	usedEnc     string
	buf         []byte
	truncated   bool
	lastByteAt  atomic.Int64
	stop        atomic.Bool
	done        chan struct{}
	closeOnce   sync.Once
}

func startPipeReader(h windows.Handle, stream io.Writer, fallbackEnc string, captureBuf bool, onWriteErr func()) *pipeStreamReader {
	pr := &pipeStreamReader{
		h:           h,
		stream:      stream,
		fallbackEnc: fallbackEnc,
		captureBuf:  captureBuf,
		onWriteErr:  onWriteErr,
		done:        make(chan struct{}),
	}
	go pr.loop()
	return pr
}

func (pr *pipeStreamReader) loop() {
	defer close(pr.done)
	chunk := make([]byte, 32*1024)
	var pending []byte

	flushPending := func(final bool) {
		if pr.stream == nil || len(pending) == 0 {
			return
		}
		if !final && len(pending) > 0 {
			// Hold up to 3 trailing incomplete UTF-8 lead/continuation bytes across chunk boundaries.
			cut := len(pending)
			for tail := 1; tail <= 3 && tail <= len(pending); tail++ {
				if utf8.RuneStart(pending[len(pending)-tail]) {
					if !utf8.FullRune(pending[len(pending)-tail:]) {
						cut = len(pending) - tail
					}
					break
				}
			}
			if cut == 0 {
				return
			}
			emit := pending[:cut]
			pr.emitStreamBytes(emit)
			rem := len(pending) - cut
			copy(pending[:rem], pending[cut:])
			pending = pending[:rem]
			return
		}
		pr.emitStreamBytes(pending)
		pending = pending[:0]
	}

	for {
		if pr.stop.Load() {
			flushPending(true)
			return
		}
		var n uint32
		err := windows.ReadFile(pr.h, chunk, &n, nil)
		if n > 0 {
			pr.lastByteAt.Store(time.Now().UnixNano())
			data := chunk[:n]
			if pr.stream != nil && !pr.streamDead {
				if len(pending) == 0 && utf8.Valid(data) {
					if _, werr := pr.stream.Write(data); werr != nil {
						pr.handleStreamWriteErr()
					}
				} else {
					pending = append(pending, data...)
					flushPending(false)
				}
			}
			if pr.captureBuf {
				if len(pr.buf) < maxStreamCaptureBytes {
					rem := maxStreamCaptureBytes - len(pr.buf)
					if len(data) <= rem {
						pr.buf = append(pr.buf, data...)
					} else {
						pr.buf = append(pr.buf, data[:rem]...)
						pr.truncated = true
					}
				} else {
					pr.truncated = true
				}
			}
		}
		if err != nil {
			flushPending(true)
			return
		}
	}
}

func (pr *pipeStreamReader) emitStreamBytes(data []byte) {
	if len(data) == 0 || pr.stream == nil || pr.streamDead {
		return
	}
	var werr error
	if utf8.Valid(data) {
		_, werr = pr.stream.Write(data)
	} else {
		decoded, enc := DecodeBytes(data, pr.fallbackEnc)
		if enc != "" && enc != "utf-8" && pr.usedEnc == "" {
			pr.usedEnc = enc
		}
		_, werr = io.WriteString(pr.stream, decoded)
	}
	if werr != nil {
		pr.handleStreamWriteErr()
	}
}

func (pr *pipeStreamReader) handleStreamWriteErr() {
	if pr.streamDead {
		return
	}
	pr.streamDead = true
	if pr.onWriteErr != nil {
		pr.onWriteErr()
	}
}

func (pr *pipeStreamReader) cancelAndClose() {
	pr.closeOnce.Do(func() {
		pr.stop.Store(true)
		for {
			select {
			case <-pr.done:
				goto finished
			default:
			}
			_ = windows.CancelIoEx(pr.h, nil)
			select {
			case <-pr.done:
				goto finished
			case <-time.After(5 * time.Millisecond):
			}
		}
	finished:
		if pr.h != 0 && pr.h != windows.InvalidHandle {
			_ = windows.CloseHandle(pr.h)
			pr.h = 0
		}
	})
}

func waitPipeDrain(
	ctx context.Context,
	outR, errR *pipeStreamReader,
	procExitAt time.Time,
	idleDrain, hardCap time.Duration,
) (detached bool, timedOut bool) {
	outClosed := false
	errClosed := false
	checkClosed := func() bool {
		if !outClosed {
			select {
			case <-outR.done:
				outClosed = true
			default:
			}
		}
		if !errClosed {
			select {
			case <-errR.done:
				errClosed = true
			default:
			}
		}
		return outClosed && errClosed
	}

	if checkClosed() {
		return false, false
	}

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	procExitNs := procExitAt.UnixNano()
	idleDrainNs := idleDrain.Nanoseconds()

	for {
		var outCh, errCh <-chan struct{}
		if !outClosed {
			outCh = outR.done
		}
		if !errClosed {
			errCh = errR.done
		}
		if outClosed && errClosed {
			return false, false
		}

		select {
		case <-outCh:
			outClosed = true
		case <-errCh:
			errClosed = true
		case <-ctx.Done():
			return false, true
		case now := <-ticker.C:
			if checkClosed() {
				return false, false
			}
			if now.Sub(procExitAt) >= hardCap {
				return true, false
			}
			lastActNs := procExitNs
			if ns := outR.lastByteAt.Load(); ns > lastActNs {
				lastActNs = ns
			}
			if ns := errR.lastByteAt.Load(); ns > lastActNs {
				lastActNs = ns
			}
			if now.UnixNano()-lastActNs >= idleDrainNs {
				return true, false
			}
		}
	}
}

// --- Helpers: fence, executable lookup, environment block, decoding ---

func resolveAndCheckCwd(root, cwd string) (string, error) {
	f, err := fence.New(root)
	if err != nil {
		return "", err
	}
	resolved, err := f.ResolveCwd(cwd)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("cwd %q: %w", resolved, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("cwd %q is not a directory", resolved)
	}
	return resolved, nil
}

func effectiveSearchPath(extra map[string]string, sandbox bool) string {
	raw := os.Getenv("PATH")
	for k, v := range extra {
		if strings.EqualFold(k, "PATH") {
			raw = v
			break
		}
	}
	if sandbox {
		return raw
	}
	return AugmentWindowsPath(raw)
}

func resolveExecutableAndCmdLine(name string, args []string, cwd, searchPath string) (appPath string, cmdLine string, err error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", "", errors.New("empty command name")
	}

	appPath, err = lookupExecutable(name, cwd, searchPath)
	if err != nil {
		return "", "", err
	}

	ext := strings.ToLower(filepath.Ext(appPath))
	if ext == ".bat" || ext == ".cmd" {
		comspec := os.Getenv("ComSpec")
		if comspec == "" {
			if p, lerr := exec.LookPath("cmd.exe"); lerr == nil {
				comspec = p
			} else {
				comspec = `C:\Windows\System32\cmd.exe`
			}
		}
		batchArgs := make([]string, 0, len(args)+3)
		batchArgs = append(batchArgs, "/d", "/c", appPath)
		batchArgs = append(batchArgs, args...)
		return comspec, windows.ComposeCommandLine(append([]string{comspec}, batchArgs...)), nil
	}

	// Support POSIX #! shebang scripts (e.g. ./script.sh, node_modules/.bin/*).
	if ext != ".exe" && ext != ".com" {
		if interpBin, interpArgs, ok := parseShebang(appPath, cwd, searchPath); ok {
			full := make([]string, 0, 1+len(interpArgs)+1+len(args))
			full = append(full, interpBin)
			full = append(full, interpArgs...)
			full = append(full, appPath)
			full = append(full, args...)
			return interpBin, windows.ComposeCommandLine(full), nil
		}
	}

	// Handle cmd.exe /c <single-script-string> cleanly without escaping inner quotes as \".
	if isCmdExe(appPath) && len(args) >= 2 {
		flag := strings.ToLower(args[len(args)-2])
		if flag == "/c" || flag == "/k" {
			prefix := windows.ComposeCommandLine(append([]string{appPath}, args[:len(args)-1]...))
			script := args[len(args)-1]
			return appPath, prefix + ` "` + script + `"`, nil
		}
	}

	full := make([]string, 0, len(args)+1)
	full = append(full, appPath)
	full = append(full, args...)
	return appPath, windows.ComposeCommandLine(full), nil
}

func parseShebang(scriptPath, cwd, searchPath string) (string, []string, bool) {
	f, err := os.Open(scriptPath)
	if err != nil {
		return "", nil, false
	}
	defer f.Close()

	var hdr [256]byte
	n, _ := f.Read(hdr[:])
	if n < 3 || hdr[0] != '#' || hdr[1] != '!' {
		return "", nil, false
	}
	lineBytes := hdr[2:n]
	if nl := bytes.IndexByte(lineBytes, '\n'); nl >= 0 {
		lineBytes = lineBytes[:nl]
	}
	line := strings.TrimSpace(strings.TrimSuffix(string(lineBytes), "\r"))
	if line == "" {
		return "", nil, false
	}
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return "", nil, false
	}

	interpName := fields[0]
	interpArgs := fields[1:]
	if strings.HasSuffix(strings.ToLower(interpName), "/env") || strings.EqualFold(interpName, "env") {
		// Skip optional -S flag in `#!/usr/bin/env -S ...`.
		idx := 0
		for idx < len(interpArgs) && strings.HasPrefix(interpArgs[idx], "-") {
			idx++
		}
		if idx >= len(interpArgs) {
			return "", nil, false
		}
		interpName = interpArgs[idx]
		interpArgs = interpArgs[idx+1:]
	}

	base := strings.ToLower(filepath.Base(strings.ReplaceAll(interpName, "\\", "/")))
	if base == "sh" || base == "bash" || base == "dash" || base == "ash" {
		if bash := DetectGitBash(); bash != "" {
			return bash, interpArgs, true
		}
	}

	if resolved, err := lookupExecutable(base, cwd, searchPath); err == nil {
		return resolved, interpArgs, true
	}
	if base == "python3" {
		if resolved, err := lookupExecutable("python", cwd, searchPath); err == nil {
			return resolved, interpArgs, true
		}
	}
	return "", nil, false
}

func isCmdExe(appPath string) bool {
	return strings.EqualFold(filepath.Base(appPath), "cmd.exe")
}

func lookupExecutable(name, cwd, searchPath string) (string, error) {
	name = fence.NormalizePOSIXPath(name)
	exts := pathExtensions()
	tryPath := func(base string) (string, bool) {
		if filepath.Ext(base) == "" {
			// Prefer native executable extensions (.exe/.com/.bat/.cmd) before extensionless POSIX shims
			// (e.g. npm.cmd over extensionless npm shell script in the same directory).
			for _, ext := range exts {
				cand := base + ext
				if info, err := os.Stat(cand); err == nil && !info.IsDir() {
					if abs, err := filepath.Abs(cand); err == nil {
						return abs, true
					}
					return cand, true
				}
			}
		}
		if info, err := os.Stat(base); err == nil && !info.IsDir() {
			if abs, err := filepath.Abs(base); err == nil {
				return abs, true
			}
			return base, true
		}
		return "", false
	}

	if filepath.IsAbs(name) {
		if p, ok := tryPath(name); ok {
			return p, nil
		}
		return "", fmt.Errorf("executable %q not found", name)
	}

	if strings.ContainsAny(name, `/\`) {
		if p, ok := tryPath(filepath.Join(cwd, name)); ok {
			return p, nil
		}
		return "", fmt.Errorf("executable %q not found", name)
	}

	for _, dir := range splitSearchPath(searchPath) {
		if dir == "" {
			continue
		}
		if !filepath.IsAbs(dir) && cwd != "" {
			dir = filepath.Join(cwd, dir)
		}
		if p, ok := tryPath(filepath.Join(dir, name)); ok {
			return p, nil
		}
	}

	found, err := exec.LookPath(name)
	if err != nil {
		return "", err
	}
	if abs, err := filepath.Abs(found); err == nil {
		return abs, nil
	}
	return found, nil
}

// splitSearchPath splits a Windows PATH string while also gracefully handling POSIX
// colon-separated entries injected by bash scripts (e.g. `export PATH="/d/bin:$PATH"`
// or `export PATH="./bin:$PATH"`), without splitting Windows drive letters like `C:\...`.
func splitSearchPath(raw string) []string {
	if raw == "" {
		return nil
	}
	var out []string
	for _, semi := range strings.Split(raw, ";") {
		semi = strings.TrimSpace(strings.Trim(semi, `"`))
		if semi == "" {
			continue
		}
		// Split on ':' ONLY when it is NOT a Windows drive prefix (`X:\` or `X:/`).
		start := 0
		for i := 0; i < len(semi); i++ {
			if semi[i] != ':' {
				continue
			}
			// Check if i is the colon of a Windows drive letter right at segment start (e.g. `C:\...` or `D:/...`).
			if i == start+1 && ((semi[start] >= 'a' && semi[start] <= 'z') || (semi[start] >= 'A' && semi[start] <= 'Z')) {
				if i+1 < len(semi) && (semi[i+1] == '\\' || semi[i+1] == '/') {
					continue
				}
			}
			seg := strings.TrimSpace(semi[start:i])
			if seg != "" {
				out = append(out, fence.NormalizePOSIXPath(seg))
			}
			start = i + 1
		}
		if tail := strings.TrimSpace(semi[start:]); tail != "" {
			out = append(out, fence.NormalizePOSIXPath(tail))
		}
	}
	return out
}

func pathExtensions() []string {
	// Only extensions runnable directly by CreateProcess or cmd.exe /d /c.
	runnable := map[string]bool{
		".exe": true,
		".com": true,
		".bat": true,
		".cmd": true,
	}
	raw := os.Getenv("PATHEXT")
	if raw == "" {
		return []string{".exe", ".com", ".bat", ".cmd"}
	}
	var out []string
	seen := make(map[string]bool, 4)
	for _, part := range strings.Split(raw, ";") {
		part = strings.ToLower(strings.TrimSpace(part))
		if part == "" {
			continue
		}
		if !strings.HasPrefix(part, ".") {
			part = "." + part
		}
		if runnable[part] && !seen[part] {
			seen[part] = true
			out = append(out, part)
		}
	}
	for _, def := range []string{".exe", ".com", ".bat", ".cmd"} {
		if !seen[def] {
			out = append(out, def)
		}
	}
	return out
}

func buildEnvBlock(extra map[string]string, sandbox bool) (*uint16, error) {
	return buildEnvBlockWithTemp(extra, sandbox, "")
}

func buildEnvBlockWithTemp(extra map[string]string, sandbox bool, sandboxTempDir string) (*uint16, error) {
	type kv struct {
		key string
		val string
	}
	envMap := make(map[string]kv)

	for _, entry := range os.Environ() {
		idx := strings.IndexByte(entry, '=')
		if idx <= 0 {
			continue
		}
		k := entry[:idx]
		v := entry[idx+1:]
		envMap[strings.ToUpper(k)] = kv{key: k, val: v}
	}

	for k, v := range extra {
		if k == "" {
			continue
		}
		envMap[strings.ToUpper(k)] = kv{key: k, val: v}
	}

	// Ensure Git Bash Unix utilities (<Git>\mingw64\bin, <Git>\usr\bin) are on PATH
	// for normal (non-sandboxed) runs, and HOME falls back to USERPROFILE when unset.
	// Inside AppContainer sandbox, preserve Windows System32 PATH so sandboxed processes
	// do not resolve into un-ACL'd MSYS2 directories (which lack ALL APPLICATION PACKAGES).
	if !sandbox {
		if pItem, ok := envMap["PATH"]; ok {
			pItem.val = AugmentWindowsPath(pItem.val)
			envMap["PATH"] = pItem
		} else if dirs := GitBashBinDirs(); len(dirs) > 0 {
			envMap["PATH"] = kv{key: "PATH", val: strings.Join(dirs, ";")}
		}
	}
	if _, hasHome := envMap["HOME"]; !hasHome {
		if up, ok := envMap["USERPROFILE"]; ok && up.val != "" {
			envMap["HOME"] = kv{key: "HOME", val: up.val}
		}
	}

	if sandbox {
		for upper := range envMap {
			if isSensitiveEnvKey(upper) {
				delete(envMap, upper)
			}
		}
		if sandboxTempDir != "" {
			envMap["TMP"] = kv{key: "TMP", val: sandboxTempDir}
			envMap["TEMP"] = kv{key: "TEMP", val: sandboxTempDir}
		}
	}

	keys := make([]string, 0, len(envMap))
	for upper := range envMap {
		keys = append(keys, upper)
	}
	sort.Strings(keys)

	var block []uint16
	for _, upper := range keys {
		item := envMap[upper]
		entry := item.key + "=" + item.val
		u16, err := windows.UTF16FromString(entry)
		if err != nil {
			// Skip malformed NUL-containing env values rather than failing the whole spawn.
			continue
		}
		block = append(block, u16...)
	}
	if len(block) == 0 {
		block = []uint16{0, 0}
	} else {
		block = append(block, 0)
	}
	return &block[0], nil
}

func isSensitiveEnvKey(upperKey string) bool {
	if strings.Contains(upperKey, "KEY") ||
		strings.Contains(upperKey, "SECRET") ||
		strings.Contains(upperKey, "TOKEN") {
		return true
	}
	if strings.HasPrefix(upperKey, "OPENAI_") ||
		strings.HasPrefix(upperKey, "ANTHROPIC_") ||
		strings.HasPrefix(upperKey, "AWS_") {
		return true
	}
	return false
}

func applyDecodedOutputs(res *types.RunResult, rawOut, rawErr []byte, fallbackEnc string) {
	outStr, outEnc := DecodeBytes(rawOut, fallbackEnc)
	errStr, errEnc := DecodeBytes(rawErr, fallbackEnc)
	res.Stdout = outStr
	res.Stderr = errStr
	if outEnc != "" && outEnc != "utf-8" {
		res.EncodingFallback = outEnc
	} else if errEnc != "" && errEnc != "utf-8" {
		res.EncodingFallback = errEnc
	}
}

func formatDisplayCommand(name string, args []string) string {
	if len(args) == 0 {
		return name
	}
	full := make([]string, 0, len(args)+1)
	full = append(full, name)
	full = append(full, args...)
	return windows.ComposeCommandLine(full)
}

func elapsedMs(start time.Time) float64 {
	return float64(time.Since(start).Microseconds()) / 1000.0
}
