package doctor

import (
	"context"
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"gofastsh/internal/types"
)

// CheckResult describes the outcome of a single diagnostic check.
type CheckResult struct {
	Name       string  `json:"name"`
	Passed     bool    `json:"passed"`
	DurationMs float64 `json:"duration_ms"`
	Details    string  `json:"details"`
}

// Report summarizes host environment detection, micro-benchmarks, and diagnostic checks.
type Report struct {
	OS                string            `json:"os"`
	Arch              string            `json:"arch"`
	GoVersion         string            `json:"go_version"`
	Tools             map[string]string `json:"tools"`
	MicroFastshMs     float64           `json:"micro_fastsh_ms"`
	MicroPowerShellMs float64           `json:"micro_powershell_ms"`
	Speedup           float64           `json:"speedup"`
	Checks            []CheckResult     `json:"checks"`
}

// coldPowerShellFn allows tests to stub cold PowerShell invocation without altering production behavior.
var coldPowerShellFn = runColdPowerShell

// Run executes toolchain detection, benchmarks, and 5 diagnostic verification checks.
func Run(ctx context.Context, exec types.ShellExecutor, runner types.ProcessRunner) Report {
	if ctx == nil {
		ctx = context.Background()
	}

	report := Report{
		OS:        runtime.GOOS,
		Arch:      runtime.GOARCH,
		GoVersion: runtime.Version(),
		Tools:     detectTools(),
	}

	// 1. Micro-command benchmark (50 built-ins vs 3 cold PowerShell runs)
	benchCheck, fastMs, psMs, speedup := checkMicroBenchmark(ctx, exec, report.Tools)
	report.MicroFastshMs = fastMs
	report.MicroPowerShellMs = psMs
	report.Speedup = speedup
	report.Checks = append(report.Checks, benchCheck)

	// 2. POSIX fidelity
	report.Checks = append(report.Checks, checkPOSIXFidelity(ctx, exec))

	// 3. Write-barrier cache coherence
	report.Checks = append(report.Checks, checkWriteBarrierCache(ctx, exec))

	// 4. CP936 / GBK encoding decode
	report.Checks = append(report.Checks, checkGBKDecode(runner))

	// 5. Orphan-child pipe-stall recovery
	report.Checks = append(report.Checks, checkOrphanPipeStall(ctx, exec, runner))

	return report
}

func detectTools() map[string]string {
	names := []string{"git", "rg", "fd", "jq", "busybox", "powershell", "pwsh"}
	tools := make(map[string]string, len(names)+1)
	for _, name := range names {
		if p, err := osexec.LookPath(name); err == nil {
			tools[name] = p
		} else {
			tools[name] = ""
		}
	}
	tools["gitbash"] = findGitBash(tools["git"])
	return tools
}

func findGitBash(gitPath string) string {
	candidates := []string{}
	if gitPath != "" {
		dir := filepath.Dir(gitPath)
		parent := filepath.Dir(dir)
		grandparent := filepath.Dir(parent)
		candidates = append(candidates,
			filepath.Join(dir, "bash.exe"),
			filepath.Join(parent, "bin", "bash.exe"),
			filepath.Join(parent, "usr", "bin", "bash.exe"),
			filepath.Join(grandparent, "bin", "bash.exe"),
			filepath.Join(grandparent, "usr", "bin", "bash.exe"),
		)
	}
	if runtime.GOOS == "windows" {
		for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)", "LOCALAPPDATA"} {
			if base := os.Getenv(env); base != "" {
				candidates = append(candidates,
					filepath.Join(base, "Git", "bin", "bash.exe"),
					filepath.Join(base, "Git", "usr", "bin", "bash.exe"),
				)
			}
		}
	}
	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return filepath.Clean(c)
		}
	}
	return ""
}

func checkMicroBenchmark(ctx context.Context, exec types.ShellExecutor, tools map[string]string) (CheckResult, float64, float64, float64) {
	start := time.Now()
	const name = "micro-command-benchmark"

	if exec == nil {
		return CheckResult{
			Name:       name,
			Passed:     false,
			DurationMs: elapsedMs(start),
			Details:    "shell executor is nil",
		}, 0, 0, 0
	}

	const fastRuns = 50
	fastSamples := make([]float64, 0, fastRuns)
	tBatch := time.Now()
	for i := 0; i < fastRuns; i++ {
		t0 := time.Now()
		res := exec.Run(ctx, "echo ok", types.RunOptions{Fresh: true, Timeout: 5 * time.Second})
		dt := elapsedMs(t0)
		if res.Error != "" || res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "ok" {
			return CheckResult{
				Name:       name,
				Passed:     false,
				DurationMs: elapsedMs(start),
				Details:    fmt.Sprintf("iteration %d failed: exit=%d err=%q stdout=%q", i+1, res.ExitCode, res.Error, strings.TrimSpace(res.Stdout)),
			}, 0, 0, 0
		}
		fastSamples = append(fastSamples, dt)
	}
	fastTotalMs := elapsedMs(tBatch)
	fastMedian := median(fastSamples)
	// On Windows ~0.5ms clock granularity, sub-ms single runs often quantize to 0.00ms.
	// Fall back to batch mean so Speedup is always accurate and never divides by zero.
	if fastMedian <= 0.01 && fastTotalMs > 0 {
		fastMedian = fastTotalMs / float64(fastRuns)
	}

	psBin := tools["powershell"]
	if psBin == "" {
		psBin = tools["pwsh"]
	}

	var psMedian float64
	var psErr error
	if psBin != "" {
		const psRuns = 3
		psSamples := make([]float64, 0, psRuns)
		for i := 0; i < psRuns; i++ {
			dt, err := coldPowerShellFn(ctx, psBin)
			if err != nil {
				psErr = err
				break
			}
			psSamples = append(psSamples, dt)
		}
		if psErr == nil && len(psSamples) > 0 {
			psMedian = median(psSamples)
		}
	}

	var speedup float64
	if fastMedian > 0 && psMedian > 0 {
		speedup = psMedian / fastMedian
	}

	details := fmt.Sprintf("%dx gofastsh median=%.3fms", fastRuns, fastMedian)
	if psMedian > 0 {
		details += fmt.Sprintf(", 3x cold PowerShell median=%.1fms (%.1fx speedup)", psMedian, speedup)
	} else if psBin == "" {
		details += " (PowerShell binary not found; baseline skipped)"
	} else if psErr != nil {
		details += fmt.Sprintf(" (PowerShell baseline error: %v)", psErr)
	}

	return CheckResult{
		Name:       name,
		Passed:     true,
		DurationMs: elapsedMs(start),
		Details:    details,
	}, fastMedian, psMedian, speedup
}

func runColdPowerShell(ctx context.Context, psBin string) (float64, error) {
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	t0 := time.Now()
	cmd := osexec.CommandContext(runCtx, psBin, "-NoLogo", "-NoProfile", "-Command", "echo ok")
	out, err := cmd.Output()
	dt := elapsedMs(t0)
	if err != nil {
		return 0, err
	}
	if strings.TrimSpace(string(out)) != "ok" {
		return 0, fmt.Errorf("unexpected powershell output %q", strings.TrimSpace(string(out)))
	}
	return dt, nil
}

func checkPOSIXFidelity(ctx context.Context, exec types.ShellExecutor) CheckResult {
	start := time.Now()
	const name = "posix-fidelity"
	if exec == nil {
		return CheckResult{Name: name, Passed: false, DurationMs: elapsedMs(start), Details: "shell executor is nil"}
	}

	type probe struct {
		label      string
		cmd        string
		want       string
		trimSpaces bool
	}

	probes := []probe{
		{label: "arith", cmd: "echo $(( 2 + 3 * 4 ))", want: "14", trimSpaces: true},
		{label: "default-var", cmd: "echo ${GOFASTSH_UNSET:-fallback}", want: "fallback", trimSpaces: true},
		{label: "quoted-spaces", cmd: `echo "a   b"`, want: "a   b", trimSpaces: false},
		{label: "pipeline-wc", cmd: `printf 'a\nb\nc\n' | wc -l`, want: "3", trimSpaces: true},
	}

	var failures []string
	for _, p := range probes {
		res := exec.Run(ctx, p.cmd, types.RunOptions{Fresh: true, Timeout: 5 * time.Second})
		got := strings.TrimRight(res.Stdout, "\r\n")
		if p.trimSpaces {
			got = strings.TrimSpace(got)
		}
		if res.Error != "" || res.ExitCode != 0 || got != p.want {
			failures = append(failures, fmt.Sprintf("%s(got=%q want=%q exit=%d err=%q)", p.label, got, p.want, res.ExitCode, res.Error))
		}
	}

	if len(failures) > 0 {
		return CheckResult{
			Name:       name,
			Passed:     false,
			DurationMs: elapsedMs(start),
			Details:    strings.Join(failures, "; "),
		}
	}

	return CheckResult{
		Name:       name,
		Passed:     true,
		DurationMs: elapsedMs(start),
		Details:    "4/4 POSIX probes passed (arith, param-default, quoted-spaces, pipeline)",
	}
}

func checkWriteBarrierCache(ctx context.Context, exec types.ShellExecutor) CheckResult {
	start := time.Now()
	const name = "write-barrier-cache"
	if exec == nil {
		return CheckResult{Name: name, Passed: false, DurationMs: elapsedMs(start), Details: "shell executor is nil"}
	}

	tmpDir, err := os.MkdirTemp("", "gofastsh-doctor-cache-*")
	if err != nil {
		return CheckResult{Name: name, Passed: false, DurationMs: elapsedMs(start), Details: "mkdirtemp: " + err.Error()}
	}
	defer os.RemoveAll(tmpDir)

	probePath := filepath.Join(tmpDir, "probe.txt")
	if err := os.WriteFile(probePath, []byte("v1\n"), 0o600); err != nil {
		return CheckResult{Name: name, Passed: false, DurationMs: elapsedMs(start), Details: "write v1: " + err.Error()}
	}

	opts := types.RunOptions{Cwd: tmpDir, Timeout: 5 * time.Second}
	r1 := exec.Run(ctx, "cat probe.txt", opts)
	got1 := cleanOutput(r1.Stdout)
	if r1.Error != "" || r1.ExitCode != 0 || got1 != "v1" {
		return CheckResult{
			Name:       name,
			Passed:     false,
			DurationMs: elapsedMs(start),
			Details:    fmt.Sprintf("initial read failed: got=%q exit=%d err=%q", got1, r1.ExitCode, r1.Error),
		}
	}

	// Overwrite via shell redirection to exercise write-barrier cache invalidation.
	w := exec.Run(ctx, "echo v2 > probe.txt", opts)
	if w.Error != "" || w.ExitCode != 0 {
		return CheckResult{
			Name:       name,
			Passed:     false,
			DurationMs: elapsedMs(start),
			Details:    fmt.Sprintf("overwrite command failed: exit=%d err=%q stderr=%q", w.ExitCode, w.Error, strings.TrimSpace(w.Stderr)),
		}
	}

	// Immediately read again without Fresh=true to verify zero stale reads.
	r2 := exec.Run(ctx, "cat probe.txt", opts)
	got2 := cleanOutput(r2.Stdout)
	if r2.Error != "" || r2.ExitCode != 0 || got2 != "v2" {
		return CheckResult{
			Name:       name,
			Passed:     false,
			DurationMs: elapsedMs(start),
			Details:    fmt.Sprintf("stale or failed read after overwrite: got=%q want=%q cache_hit=%v exit=%d err=%q", got2, "v2", r2.CacheHit, r2.ExitCode, r2.Error),
		}
	}

	return CheckResult{
		Name:       name,
		Passed:     true,
		DurationMs: elapsedMs(start),
		Details:    "read v1 -> overwrite v2 -> immediate read returned v2 (0 stale reads)",
	}
}

func checkGBKDecode(runner types.ProcessRunner) CheckResult {
	start := time.Now()
	const name = "cp936-gbk-decode"
	if runner == nil {
		return CheckResult{Name: name, Passed: false, DurationMs: elapsedMs(start), Details: "process runner is nil"}
	}

	raw := []byte{0xD6, 0xD0, 0xCE, 0xC4} // "中文" in CP936/GBK
	decoded, usedEnc := runner.DecodeBytes(raw, "gbk")
	if decoded != "中文" {
		return CheckResult{
			Name:       name,
			Passed:     false,
			DurationMs: elapsedMs(start),
			Details:    fmt.Sprintf("got %q (enc=%q), want %q", decoded, usedEnc, "中文"),
		}
	}

	return CheckResult{
		Name:       name,
		Passed:     true,
		DurationMs: elapsedMs(start),
		Details:    fmt.Sprintf("decoded 0xD6D0CEC4 -> %q (encoding=%s)", decoded, usedEnc),
	}
}

func checkOrphanPipeStall(ctx context.Context, exec types.ShellExecutor, runner types.ProcessRunner) CheckResult {
	start := time.Now()
	const name = "orphan-pipe-stall"
	if runner == nil && exec == nil {
		return CheckResult{Name: name, Passed: false, DurationMs: elapsedMs(start), Details: "both exec and runner are nil"}
	}

	tmpDir, err := os.MkdirTemp("", "gofastsh-doctor-orphan-*")
	if err != nil {
		return CheckResult{Name: name, Passed: false, DurationMs: elapsedMs(start), Details: "mkdirtemp: " + err.Error()}
	}
	defer os.RemoveAll(tmpDir)

	opts := types.RunOptions{
		Cwd:       os.TempDir(),
		Timeout:   6 * time.Second,
		IdleDrain: 150 * time.Millisecond,
	}

	var res types.RunResult
	t0 := time.Now()
	if runtime.GOOS == "windows" {
		scriptPath := filepath.Join(tmpDir, "orphan.cmd")
		scriptBody := "@echo off\r\necho READY\r\nstart /b \"\" cmd /c \"ping -n 6 127.0.0.1 >nul\"\r\n"
		if err := os.WriteFile(scriptPath, []byte(scriptBody), 0o600); err != nil {
			return CheckResult{Name: name, Passed: false, DurationMs: elapsedMs(start), Details: "write script: " + err.Error()}
		}
		if runner != nil {
			res = runner.ExecExternal(ctx, "cmd.exe", []string{"/c", scriptPath}, opts)
		} else {
			res = exec.Run(ctx, fmt.Sprintf("cmd.exe /c %q", filepath.ToSlash(scriptPath)), opts)
		}
	} else {
		if runner != nil {
			res = runner.ExecExternal(ctx, "sh", []string{"-c", "echo READY; (sleep 5) &"}, opts)
		} else {
			res = exec.Run(ctx, "echo READY; (sleep 5) &", opts)
		}
	}
	elapsed := time.Since(t0)

	// Best-effort cleanup of the tracked detached sleeper child so no stray process lingers.
	if runner != nil && res.DetachedPID > 0 {
		for _, sess := range runner.ListSessions() {
			if sess.PID == res.DetachedPID {
				_ = runner.KillSession(sess.ID)
				break
			}
		}
	}

	const maxAllowed = 2500 * time.Millisecond
	hasReady := strings.Contains(res.Stdout, "READY")
	passed := elapsed < maxAllowed && hasReady && res.Error == "" && !res.TimedOut
	details := fmt.Sprintf("returned in %.0fms (limit 2500ms), ready=%v, detached_pipe=%v",
		float64(elapsed)/float64(time.Millisecond), hasReady, res.DetachedPipe)
	if res.Error != "" {
		details += fmt.Sprintf(", err=%q", res.Error)
	}
	if res.TimedOut {
		details += ", timed_out=true"
	}

	return CheckResult{
		Name:       name,
		Passed:     passed,
		DurationMs: elapsedMs(start),
		Details:    details,
	}
}

// FormatReport formats a diagnostic Report as a concise human-readable terminal summary.
func FormatReport(r Report) string {
	var b strings.Builder

	fmt.Fprintf(&b, "gofastsh doctor (%s/%s, %s)\n", r.OS, r.Arch, r.GoVersion)
	b.WriteString(strings.Repeat("=", 60))
	b.WriteString("\n\nToolchain:\n")

	order := []string{"git", "gitbash", "rg", "fd", "jq", "busybox", "powershell", "pwsh"}
	seen := make(map[string]bool, len(order))
	for _, k := range order {
		if v, ok := r.Tools[k]; ok {
			seen[k] = true
			writeToolLine(&b, k, v)
		}
	}
	var extras []string
	for k := range r.Tools {
		if !seen[k] {
			extras = append(extras, k)
		}
	}
	sort.Strings(extras)
	for _, k := range extras {
		writeToolLine(&b, k, r.Tools[k])
	}

	b.WriteString("\nMicro-Command Benchmark:\n")
	fmt.Fprintf(&b, "  gofastsh median   : %.2f ms\n", r.MicroFastshMs)
	if r.MicroPowerShellMs > 0 {
		fmt.Fprintf(&b, "  PowerShell median : %.1f ms\n", r.MicroPowerShellMs)
		fmt.Fprintf(&b, "  Speedup           : %.1fx\n", r.Speedup)
	} else {
		b.WriteString("  PowerShell median : n/a\n")
	}

	b.WriteString("\nDiagnostic Checks:\n")
	passedCount := 0
	for _, c := range r.Checks {
		status := "FAIL"
		if c.Passed {
			status = "PASS"
			passedCount++
		}
		fmt.Fprintf(&b, "  [%s] %-24s (%6.1f ms) %s\n", status, c.Name, c.DurationMs, c.Details)
	}

	fmt.Fprintf(&b, "\nSummary: %d/%d checks passed\n", passedCount, len(r.Checks))
	return b.String()
}

func writeToolLine(b *strings.Builder, name, path string) {
	if path == "" {
		fmt.Fprintf(b, "  %-12s : (not found)\n", name)
		return
	}
	fmt.Fprintf(b, "  %-12s : %s\n", name, path)
}

func cleanOutput(s string) string {
	s = strings.TrimPrefix(s, "\ufeff")
	return strings.TrimSpace(s)
}

func elapsedMs(start time.Time) float64 {
	return float64(time.Since(start)) / float64(time.Millisecond)
}

func median(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := make([]float64, len(vals))
	copy(cp, vals)
	sort.Float64s(cp)
	mid := len(cp) / 2
	if len(cp)%2 == 1 {
		return cp[mid]
	}
	return (cp[mid-1] + cp[mid]) / 2
}
