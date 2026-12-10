package doctor

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gofastsh/internal/types"
)

type mockShellExecutor struct {
	staleCache bool
	cachedRead string
}

func (m *mockShellExecutor) Run(ctx context.Context, command string, opts types.RunOptions) types.RunResult {
	switch command {
	case "echo ok":
		time.Sleep(100 * time.Microsecond)
		return types.RunResult{Command: command, ExitCode: 0, Stdout: "ok\n", Tier: "tier0_builtin"}
	case "echo $(( 2 + 3 * 4 ))":
		return types.RunResult{Command: command, ExitCode: 0, Stdout: "14\n", Tier: "tier0_posix"}
	case "echo ${GOFASTSH_UNSET:-fallback}":
		return types.RunResult{Command: command, ExitCode: 0, Stdout: "fallback\n", Tier: "tier0_posix"}
	case `echo "a   b"`:
		return types.RunResult{Command: command, ExitCode: 0, Stdout: "a   b\n", Tier: "tier0_posix"}
	case `printf 'a\nb\nc\n' | wc -l`:
		return types.RunResult{Command: command, ExitCode: 0, Stdout: "3\n", Tier: "tier0_posix"}
	case "cat probe.txt":
		if m.staleCache && m.cachedRead != "" {
			return types.RunResult{Command: command, ExitCode: 0, Stdout: m.cachedRead, CacheHit: true, Tier: "tier0_builtin"}
		}
		data, err := os.ReadFile(filepath.Join(opts.Cwd, "probe.txt"))
		if err != nil {
			return types.RunResult{Command: command, ExitCode: 1, Error: err.Error()}
		}
		m.cachedRead = string(data)
		return types.RunResult{Command: command, ExitCode: 0, Stdout: string(data), Tier: "tier0_builtin"}
	case "echo v2 > probe.txt":
		if err := os.WriteFile(filepath.Join(opts.Cwd, "probe.txt"), []byte("v2\n"), 0o600); err != nil {
			return types.RunResult{Command: command, ExitCode: 1, Error: err.Error()}
		}
		if !m.staleCache {
			m.cachedRead = ""
		}
		return types.RunResult{Command: command, ExitCode: 0, Tier: "tier0_posix"}
	default:
		return types.RunResult{Command: command, ExitCode: 1, Error: "unexpected command: " + command}
	}
}

func (m *mockShellExecutor) RunBatch(ctx context.Context, items []types.BatchItem, baseOpts types.RunOptions) types.BatchResult {
	return types.BatchResult{}
}

func (m *mockShellExecutor) InvalidateAll()        {}
func (m *mockShellExecutor) Stats() map[string]any { return nil }
func (m *mockShellExecutor) Close() error          { return nil }

type mockProcessRunner struct {
	badGBK       bool
	killedIDs    []string
	sessions     []types.SessionInfo
	execDelay    time.Duration
}

func (m *mockProcessRunner) ExecExternal(ctx context.Context, name string, args []string, opts types.RunOptions) types.RunResult {
	if m.execDelay > 0 {
		time.Sleep(m.execDelay)
	}
	m.sessions = []types.SessionInfo{
		{ID: "det-1", Kind: "detached_child", PID: 9876, Alive: true, StartedAt: time.Now()},
	}
	return types.RunResult{
		Command:      name,
		ExitCode:     0,
		Stdout:       "READY\r\n",
		DurationMs:   160,
		Tier:         "tier2_exec",
		DetachedPipe: true,
		DetachedPID:  9876,
	}
}

func (m *mockProcessRunner) ExecWarmShell(ctx context.Context, shellKind string, script string, opts types.RunOptions) types.RunResult {
	return types.RunResult{}
}

func (m *mockProcessRunner) DecodeBytes(raw []byte, fallbackEnc string) (string, string) {
	if m.badGBK {
		return "????", "utf-8"
	}
	if bytes.Equal(raw, []byte{0xD6, 0xD0, 0xCE, 0xC4}) && (fallbackEnc == "gbk" || fallbackEnc == "cp936") {
		return "中文", "gbk"
	}
	return string(raw), "utf-8"
}

func (m *mockProcessRunner) ListSessions() []types.SessionInfo {
	return m.sessions
}

func (m *mockProcessRunner) KillSession(id string) error {
	m.killedIDs = append(m.killedIDs, id)
	return nil
}

func (m *mockProcessRunner) Close() error { return nil }

func TestRunAllChecksPass(t *testing.T) {
	origPS := coldPowerShellFn
	coldPowerShellFn = func(ctx context.Context, psBin string) (float64, error) {
		return 240.0, nil
	}
	t.Cleanup(func() { coldPowerShellFn = origPS })

	exec := &mockShellExecutor{}
	runner := &mockProcessRunner{execDelay: 10 * time.Millisecond}

	rep := Run(context.Background(), exec, runner)

	if rep.OS == "" || rep.Arch == "" || rep.GoVersion == "" {
		t.Fatalf("missing runtime info: %+v", rep)
	}
	for _, tool := range []string{"git", "gitbash", "rg", "fd", "jq", "busybox", "powershell", "pwsh"} {
		if _, ok := rep.Tools[tool]; !ok {
			t.Errorf("expected tool key %q in report.Tools", tool)
		}
	}
	if len(rep.Checks) != 5 {
		t.Fatalf("expected 5 diagnostic checks, got %d", len(rep.Checks))
	}
	for _, c := range rep.Checks {
		if !c.Passed {
			t.Errorf("check %q failed unexpectedly: %s", c.Name, c.Details)
		}
	}
	if rep.MicroFastshMs <= 0 {
		t.Errorf("expected positive MicroFastshMs, got %v", rep.MicroFastshMs)
	}
	if rep.Tools["powershell"] != "" || rep.Tools["pwsh"] != "" {
		if rep.MicroPowerShellMs != 240.0 || rep.Speedup <= 0 {
			t.Errorf("expected stubbed PowerShell baseline 240ms & positive speedup, got ps=%.2f speedup=%.2f", rep.MicroPowerShellMs, rep.Speedup)
		}
	}
	if len(runner.killedIDs) != 1 || runner.killedIDs[0] != "det-1" {
		t.Errorf("expected detached check cleanup to kill det-1, killed=%v", runner.killedIDs)
	}
}

func TestRunDetectsStaleCacheAndBadGBK(t *testing.T) {
	origPS := coldPowerShellFn
	coldPowerShellFn = func(ctx context.Context, psBin string) (float64, error) {
		return 200.0, nil
	}
	t.Cleanup(func() { coldPowerShellFn = origPS })

	exec := &mockShellExecutor{staleCache: true}
	runner := &mockProcessRunner{badGBK: true}

	rep := Run(context.Background(), exec, runner)

	byName := make(map[string]CheckResult, len(rep.Checks))
	for _, c := range rep.Checks {
		byName[c.Name] = c
	}
	if byName["write-barrier-cache"].Passed {
		t.Fatalf("expected write-barrier-cache to fail on stale read")
	}
	if byName["cp936-gbk-decode"].Passed {
		t.Fatalf("expected cp936-gbk-decode to fail on bad GBK decoding")
	}
}

func TestFormatReport(t *testing.T) {
	rep := Report{
		OS:                "windows",
		Arch:              "amd64",
		GoVersion:         "go1.26.8",
		Tools:             map[string]string{"git": `C:\Program Files\Git\cmd\git.exe`, "gitbash": `C:\Program Files\Git\bin\bash.exe`, "rg": "", "powershell": `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`},
		MicroFastshMs:     0.45,
		MicroPowerShellMs: 225.0,
		Speedup:           500.0,
		Checks: []CheckResult{
			{Name: "micro-command-benchmark", Passed: true, DurationMs: 680.2, Details: "500.0x speedup"},
			{Name: "posix-fidelity", Passed: true, DurationMs: 2.1, Details: "4/4 passed"},
			{Name: "write-barrier-cache", Passed: false, DurationMs: 1.4, Details: "stale read detected"},
		},
	}

	out := FormatReport(rep)
	for _, needle := range []string{
		"gofastsh doctor (windows/amd64, go1.26.8)",
		"gitbash",
		"(not found)",
		"0.45 ms",
		"225.0 ms",
		"500.0x",
		"[PASS] micro-command-benchmark",
		"[FAIL] write-barrier-cache",
		"Summary: 2/3 checks passed",
	} {
		if !strings.Contains(out, needle) {
			t.Errorf("FormatReport missing %q:\n%s", needle, out)
		}
	}
}
