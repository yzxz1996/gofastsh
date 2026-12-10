package shell

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"gofastsh/internal/types"
)

// --- Mocks ---

type extCall struct {
	name string
	args []string
	opts types.RunOptions
}

type warmCall struct {
	shellKind string
	script    string
	opts      types.RunOptions
}

type mockRunner struct {
	mu        sync.Mutex
	extCalls  []extCall
	warmCalls []warmCall
	extFn     func(ctx context.Context, name string, args []string, opts types.RunOptions) types.RunResult
	warmFn    func(ctx context.Context, shellKind string, script string, opts types.RunOptions) types.RunResult
}

func (m *mockRunner) ExecExternal(ctx context.Context, name string, args []string, opts types.RunOptions) types.RunResult {
	m.mu.Lock()
	m.extCalls = append(m.extCalls, extCall{
		name: name,
		args: append([]string(nil), args...),
		opts: opts,
	})
	fn := m.extFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, name, args, opts)
	}
	return types.RunResult{
		ExitCode: 2,
		Stderr:   fmt.Sprintf("mock external %s %v failed\n", name, args),
		Tier:     "tier2_exec",
	}
}

func (m *mockRunner) ExecWarmShell(ctx context.Context, shellKind string, script string, opts types.RunOptions) types.RunResult {
	m.mu.Lock()
	m.warmCalls = append(m.warmCalls, warmCall{
		shellKind: shellKind,
		script:    script,
		opts:      opts,
	})
	fn := m.warmFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, shellKind, script, opts)
	}
	return types.RunResult{
		ExitCode: 0,
		Stdout:   "warm:" + shellKind + ":" + script + "\n",
		Tier:     "tier1_warm",
	}
}

func (m *mockRunner) DecodeBytes(raw []byte, _ string) (string, string) { return string(raw), "utf-8" }
func (m *mockRunner) ListSessions() []types.SessionInfo                 { return nil }
func (m *mockRunner) KillSession(string) error                          { return nil }
func (m *mockRunner) Close() error                                      { return nil }

type mockFetcher struct {
	mu    sync.Mutex
	calls []types.FetchOptions
	fn    func(ctx context.Context, opts types.FetchOptions) types.FetchResult
}

func (m *mockFetcher) Fetch(ctx context.Context, opts types.FetchOptions) types.FetchResult {
	m.mu.Lock()
	m.calls = append(m.calls, opts)
	fn := m.fn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, opts)
	}
	return types.FetchResult{
		URL:        opts.URL,
		StatusCode: 200,
		Distilled:  "# Mock Page\nFetched: " + opts.URL + "\n",
		CacheHit:   !opts.Fresh,
	}
}

type mockFilter struct {
	mu       sync.Mutex
	maxSeen  []int
	truncate bool
}

func (m *mockFilter) CleanAndTrim(stdout, stderr string, maxBytes int) (string, string, bool, string, int) {
	m.mu.Lock()
	m.maxSeen = append(m.maxSeen, maxBytes)
	m.mu.Unlock()
	if len(stdout) > maxBytes {
		saved := len(stdout) - maxBytes
		return stdout[:maxBytes], stderr, true, "spill.log", saved
	}
	return stdout, stderr, m.truncate, "", 0
}

type mockMetrics struct {
	mu     sync.Mutex
	events []types.MetricsEvent
}

func (m *mockMetrics) Record(ev types.MetricsEvent) {
	m.mu.Lock()
	m.events = append(m.events, ev)
	m.mu.Unlock()
}

func (m *mockMetrics) Summary(int) types.MetricsSummary {
	m.mu.Lock()
	defer m.mu.Unlock()
	return types.MetricsSummary{TotalCommands: len(m.events)}
}

// --- Tests ---

func TestPOSIXFidelity(t *testing.T) {
	dir := t.TempDir()
	eng := NewEngine(&mockRunner{}, nil, nil, nil)
	defer eng.Close()

	ctx := context.Background()
	opts := types.RunOptions{Cwd: dir}

	cases := []struct {
		name     string
		cmd      string
		wantExit int
		wantOut  string
	}{
		{
			name:     "arithmetic expansion",
			cmd:      `echo $(( 2 + 3 * 4 ))`,
			wantExit: 0,
			wantOut:  "14\n",
		},
		{
			name:     "default parameter expansion",
			cmd:      `echo ${MISSING:-default}`,
			wantExit: 0,
			wantOut:  "default\n",
		},
		{
			name:     "string length expansion",
			cmd:      `X=abcdef; echo ${#X}`,
			wantExit: 0,
			wantOut:  "6\n",
		},
		{
			name:     "quoted exact spaces preserved",
			cmd:      `printf '%s\n' "hello   world"`,
			wantExit: 0,
			wantOut:  "hello   world\n",
		},
		{
			name:     "pipeline printf to wc -l",
			cmd:      `printf 'a\nb\nc\n' | wc -l`,
			wantExit: 0,
			wantOut:  "3\n",
		},
		{
			name:     "logical OR recovery",
			cmd:      `false || echo recovered`,
			wantExit: 0,
			wantOut:  "recovered\n",
		},
		{
			name:     "logical AND success",
			cmd:      `true && echo ok`,
			wantExit: 0,
			wantOut:  "ok\n",
		},
		{
			name:     "logical AND short-circuit",
			cmd:      `false && echo nope`,
			wantExit: 1,
			wantOut:  "",
		},
		{
			name:     "for loop and command substitution",
			cmd:      `for x in 1 2 3; do printf '%s,' "$x"; done; echo $(echo done)`,
			wantExit: 0,
			wantOut:  "1,2,3,done\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := eng.Run(ctx, tc.cmd, opts)
			if res.ExitCode != tc.wantExit {
				t.Fatalf("cmd %q: exit=%d (want %d), stdout=%q, stderr=%q", tc.cmd, res.ExitCode, tc.wantExit, res.Stdout, res.Stderr)
			}
			if res.Stdout != tc.wantOut {
				t.Fatalf("cmd %q: stdout=%q, want %q", tc.cmd, res.Stdout, tc.wantOut)
			}
		})
	}
}

func TestTier0Builtins(t *testing.T) {
	dir := t.TempDir()

	// Build fixture workspace.
	mustWrite := func(rel, content string) {
		t.Helper()
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite("alpha.txt", "line1\nline2\nline3\nline4\nline5\n")
	mustWrite("beta.txt", "line1\nline2-changed\nline3\nline4\nline5\n")
	mustWrite("src/main.go", `package main

type Server struct {
	Addr string
}

type Handler interface {
	Handle()
}

func NewServer(addr string) *Server {
	return &Server{Addr: addr}
}

func (s *Server) Start() error {
	// TODO: bind port
	return nil
}
`)
	mustWrite("src/app.py", `class Worker:
    def run_task(self):
        # todo: implement
        pass

def helper_fn(x):
    return x + 1
`)
	mustWrite("src/util.ts", `export interface Config {
  host: string;
}

export async function loadConfig(path: string): Promise<Config> {
  // TODO: parse json
  return { host: path };
}
`)
	mustWrite("src/lib.rs", `pub struct Engine {}
pub fn init_engine() -> Engine {
    Engine {}
}
`)
	mustWrite("src/Service.java", `public class Service {
    public String fetchStatus(int id) {
        return "ok";
    }
}
`)
	mustWrite("src/calc.h", `struct Point {
    int x;
    int y;
};
int compute_sum(int a, int b);
`)
	mustWrite("src/calc.cpp", `class Calculator {
};
int add_values(int a, int b) {
    return a + b;
}
`)
	mustWrite("src/binary.bin", "TODO\x00binary\x00file\n")
	mustWrite(".git/ignored.go", "package git\nfunc IgnoredGitFunc() {}\n// TODO: ignored\n")
	mustWrite("node_modules/pkg/index.js", "function IgnoredNodeFunc() {}\n// TODO: ignored\n")

	fetcher := &mockFetcher{}
	metrics := &mockMetrics{}
	eng := NewEngine(&mockRunner{}, fetcher, nil, metrics)
	defer eng.Close()

	ctx := context.Background()
	opts := types.RunOptions{Cwd: dir}

	t.Run("cat and cat -n", func(t *testing.T) {
		r := eng.Run(ctx, `cat alpha.txt`, opts)
		if r.ExitCode != 0 || r.Stdout != "line1\nline2\nline3\nline4\nline5\n" {
			t.Fatalf("cat failed: %+v", r)
		}
		// Second read should hit WorkspaceCache!
		r2 := eng.Run(ctx, `cat -n alpha.txt`, opts)
		if r2.ExitCode != 0 || !r2.CacheHit {
			t.Fatalf("cat -n expected cache hit: %+v", r2)
		}
		if !strings.Contains(r2.Stdout, "1\tline1\n") || !strings.Contains(r2.Stdout, "5\tline5\n") {
			t.Fatalf("unexpected cat -n output: %q", r2.Stdout)
		}
	})

	t.Run("slice", func(t *testing.T) {
		r := eng.Run(ctx, `slice alpha.txt 2-4`, opts)
		if r.ExitCode != 0 {
			t.Fatalf("slice failed: %+v", r)
		}
		want := "2: line2\n3: line3\n4: line4\n"
		if r.Stdout != want {
			t.Fatalf("slice got %q, want %q", r.Stdout, want)
		}
	})

	t.Run("head and tail", func(t *testing.T) {
		rh := eng.Run(ctx, `head -n 2 alpha.txt`, opts)
		if rh.ExitCode != 0 || rh.Stdout != "line1\nline2\n" {
			t.Fatalf("head failed: %+v", rh)
		}
		rt := eng.Run(ctx, `tail -n 2 alpha.txt`, opts)
		if rt.ExitCode != 0 || rt.Stdout != "line4\nline5\n" {
			t.Fatalf("tail failed: %+v", rt)
		}
		rp := eng.Run(ctx, `cat alpha.txt | head -n 3 | tail -n 1`, opts)
		if rp.ExitCode != 0 || rp.Stdout != "line3\n" {
			t.Fatalf("pipeline head|tail failed: %+v", rp)
		}
	})

	t.Run("rg -i and rg --counts skipping binary and ignored dirs", func(t *testing.T) {
		ri := eng.Run(ctx, `rg -i todo`, opts)
		if ri.ExitCode != 0 {
			t.Fatalf("rg -i failed: %+v", ri)
		}
		if !strings.Contains(ri.Stdout, "src/main.go:") || !strings.Contains(ri.Stdout, "src/app.py:") || !strings.Contains(ri.Stdout, "src/util.ts:") {
			t.Fatalf("rg -i missing expected matches: %q", ri.Stdout)
		}
		if strings.Contains(ri.Stdout, "binary.bin") || strings.Contains(ri.Stdout, ".git") || strings.Contains(ri.Stdout, "node_modules") {
			t.Fatalf("rg -i leaked binary or ignored dir: %q", ri.Stdout)
		}

		rc := eng.Run(ctx, `rg --counts -i todo`, opts)
		if rc.ExitCode != 0 {
			t.Fatalf("rg --counts failed: %+v", rc)
		}
		if !strings.Contains(rc.Stdout, "src/main.go:1\n") || !strings.Contains(rc.Stdout, "src/app.py:1\n") || !strings.Contains(rc.Stdout, "src/util.ts:1\n") {
			t.Fatalf("unexpected rg --counts output: %q", rc.Stdout)
		}

		// Glob filter + repeatable -e
		rg := eng.Run(ctx, `rg -g '*.go' -e NewServer -e Handler`, opts)
		if rg.ExitCode != 0 {
			t.Fatalf("rg -g -e failed: %+v", rg)
		}
		if !strings.Contains(rg.Stdout, "NewServer") || !strings.Contains(rg.Stdout, "Handler") || strings.Contains(rg.Stdout, "app.py") {
			t.Fatalf("unexpected rg -g -e output: %q", rg.Stdout)
		}

		// -l (files with matches), -F (fixed literal), -v (invert), piped grep, command substitution
		rl := eng.Run(ctx, `rg -l -i todo`, opts)
		if rl.ExitCode != 0 || !strings.Contains(rl.Stdout, "src/main.go\n") || !strings.Contains(rl.Stdout, "src/app.py\n") {
			t.Fatalf("rg -l failed: %+v", rl)
		}
		rfixed := eng.Run(ctx, `rg -F 'Promise<Config>' src`, opts)
		if rfixed.ExitCode != 0 || !strings.Contains(rfixed.Stdout, "src/util.ts:") {
			t.Fatalf("rg -F failed: %+v", rfixed)
		}
		rinv := eng.Run(ctx, `printf 'keep1\ndrop\nkeep2\n' | grep -v drop`, opts)
		if rinv.ExitCode != 0 || rinv.Stdout != "keep1\nkeep2\n" {
			t.Fatalf("grep -v piped failed: %+v", rinv)
		}
		rsub := eng.Run(ctx, `echo "cnt=$(rg -c line alpha.txt)"`, opts)
		if rsub.ExitCode != 0 || rsub.Stdout != "cnt=5\n" {
			t.Fatalf("command substitution with rg failed: %+v", rsub)
		}
	})

	t.Run("fd -e go, -t d, -g glob, pattern+root", func(t *testing.T) {
		rf := eng.Run(ctx, `fd -e go`, opts)
		if rf.ExitCode != 0 {
			t.Fatalf("fd -e go failed: %+v", rf)
		}
		if strings.TrimSpace(rf.Stdout) != "src/main.go" {
			t.Fatalf("fd -e go got %q, want %q", rf.Stdout, "src/main.go")
		}

		rd := eng.Run(ctx, `fd -t d`, opts)
		if rd.ExitCode != 0 {
			t.Fatalf("fd -t d failed: %+v", rd)
		}
		if strings.TrimSpace(rd.Stdout) != "src" {
			t.Fatalf("fd -t d got %q, want %q", rd.Stdout, "src")
		}

		rgf := eng.Run(ctx, `fd -g '*.ts' src`, opts)
		if rgf.ExitCode != 0 || strings.TrimSpace(rgf.Stdout) != "src/util.ts" {
			t.Fatalf("fd -g '*.ts' src failed: %+v", rgf)
		}
	})

	t.Run("outline and outline --match", func(t *testing.T) {
		ro := eng.Run(ctx, `outline src`, opts)
		if ro.ExitCode != 0 {
			t.Fatalf("outline failed: %+v", ro)
		}
		for _, want := range []string{
			"src/main.go:3: type Server struct",
			"src/main.go:7: type Handler interface",
			"src/main.go:11: func NewServer(addr string) *Server",
			"src/main.go:15: func (s *Server) Start() error",
			"src/app.py:1: class Worker:",
			"src/app.py:2: def run_task(self):",
			"src/util.ts:1: export interface Config",
			"src/util.ts:5: export async function loadConfig",
			"src/lib.rs:1: pub struct Engine",
			"src/lib.rs:2: pub fn init_engine()",
			"src/Service.java:1: public class Service",
			"src/Service.java:2: public String fetchStatus(int id)",
			"src/calc.h:1: struct Point",
			"src/calc.h:5: int compute_sum(int a, int b);",
			"src/calc.cpp:1: class Calculator",
			"src/calc.cpp:3: int add_values(int a, int b)",
		} {
			if !strings.Contains(ro.Stdout, want) {
				t.Fatalf("outline missing %q in:\n%s", want, ro.Stdout)
			}
		}

		rm := eng.Run(ctx, `outline --match 'NewServer|init_engine' src`, opts)
		if rm.ExitCode != 0 {
			t.Fatalf("outline --match failed: %+v", rm)
		}
		if !strings.Contains(rm.Stdout, "NewServer") || !strings.Contains(rm.Stdout, "init_engine") || strings.Contains(rm.Stdout, "Worker") {
			t.Fatalf("outline --match unexpected output:\n%s", rm.Stdout)
		}
	})

	t.Run("diff -u", func(t *testing.T) {
		rd := eng.Run(ctx, `diff -u alpha.txt beta.txt`, opts)
		if rd.ExitCode != 1 {
			t.Fatalf("diff -u expected exit 1 for different files, got %d (stderr=%q)", rd.ExitCode, rd.Stderr)
		}
		if !strings.Contains(rd.Stdout, "--- alpha.txt\n+++ beta.txt\n") || !strings.Contains(rd.Stdout, "-line2\n+line2-changed\n") {
			t.Fatalf("unexpected diff -u output:\n%s", rd.Stdout)
		}

		rsame := eng.Run(ctx, `diff -u alpha.txt alpha.txt`, opts)
		if rsame.ExitCode != 0 || rsame.Stdout != "" {
			t.Fatalf("diff identical files failed: %+v", rsame)
		}
	})

	t.Run("fetch mocked and nil fetcher", func(t *testing.T) {
		rf := eng.Run(ctx, `fetch --fresh --raw --max-chars 500 --query "go" --section "Intro" --find "main" --lines 1-10 https://example.com/doc`, opts)
		if rf.ExitCode != 0 {
			t.Fatalf("fetch failed: %+v", rf)
		}
		if !strings.Contains(rf.Stdout, "Fetched: https://example.com/doc") {
			t.Fatalf("unexpected fetch output: %q", rf.Stdout)
		}
		if len(fetcher.calls) != 1 {
			t.Fatalf("expected 1 fetch call, got %d", len(fetcher.calls))
		}
		gotOpt := fetcher.calls[0]
		if !gotOpt.Fresh || !gotOpt.Raw || gotOpt.MaxChars != 500 || gotOpt.Query != "go" || gotOpt.Section != "Intro" || gotOpt.Find != "main" || gotOpt.Lines != "1-10" || gotOpt.URL != "https://example.com/doc" {
			t.Fatalf("fetch options parsed incorrectly: %+v", gotOpt)
		}

		// Nil fetcher must exit 1 with clear error.
		engNoFetch := NewEngine(&mockRunner{}, nil, nil, nil)
		defer engNoFetch.Close()
		rnil := engNoFetch.Run(ctx, `fetch https://example.com`, opts)
		if rnil.ExitCode != 1 || !strings.Contains(rnil.Stderr, "not configured") {
			t.Fatalf("expected exit 1 for nil fetcher, got %+v", rnil)
		}
	})

	t.Run("misc utility builtins", func(t *testing.T) {
		rb := eng.Run(ctx, `basename /a/b/file.txt .txt`, opts)
		if rb.ExitCode != 0 || rb.Stdout != "file\n" {
			t.Fatalf("basename failed: %+v", rb)
		}
		rd := eng.Run(ctx, `dirname /a/b/file.txt`, opts)
		if rd.ExitCode != 0 || rd.Stdout != "/a/b\n" {
			t.Fatalf("dirname failed: %+v", rd)
		}
		rdate := eng.Run(ctx, `date -u +%Y`, opts)
		if rdate.ExitCode != 0 || len(strings.TrimSpace(rdate.Stdout)) != 4 {
			t.Fatalf("date failed: %+v", rdate)
		}
		rh := eng.Run(ctx, `hostname`, opts)
		if rh.ExitCode != 0 || strings.TrimSpace(rh.Stdout) == "" {
			t.Fatalf("hostname failed: %+v", rh)
		}
		rw := eng.Run(ctx, `whoami`, opts)
		if rw.ExitCode != 0 || strings.TrimSpace(rw.Stdout) == "" {
			t.Fatalf("whoami failed: %+v", rw)
		}
		re := eng.Run(ctx, `export MY_TEST_VAR=hello123; printenv MY_TEST_VAR`, opts)
		if re.ExitCode != 0 || re.Stdout != "hello123\n" {
			t.Fatalf("printenv failed: %+v", re)
		}
	})

	if metrics.Summary(10).TotalCommands == 0 {
		t.Fatal("expected metrics events to be recorded")
	}
}

func TestFailClosedUnknownFlagFallback(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "foo.txt"), []byte("foo\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	runner := &mockRunner{
		extFn: func(_ context.Context, name string, args []string, _ types.RunOptions) types.RunResult {
			return types.RunResult{
				ExitCode: 2,
				Stderr:   fmt.Sprintf("external %s rejected unknown flag: %v\n", name, args),
				Tier:     "tier2_exec",
			}
		},
	}
	eng := NewEngine(runner, nil, nil, nil)
	defer eng.Close()

	res := eng.Run(context.Background(), `rg --totally-unknown-flag foo`, types.RunOptions{Cwd: dir})
	if res.ExitCode == 0 {
		t.Fatalf("IRON RULE VIOLATION: unknown flag returned exit 0! result=%+v", res)
	}
	if !res.Fallback {
		t.Fatalf("expected Fallback=true on unknown flag delegation, got %+v", res)
	}
	if len(runner.extCalls) != 1 || runner.extCalls[0].name != "rg" {
		t.Fatalf("expected external delegation to rg, got calls=%+v", runner.extCalls)
	}

	// Verify all fail-closed builtins delegate cleanly on unknown flags.
	for _, tc := range []struct {
		cmd  string
		want string
	}{
		{`grep --totally-unknown foo foo.txt`, "grep"},
		{`fd --totally-unknown`, "fd"},
		{`diff --totally-unknown foo.txt foo.txt`, "diff"},
		{`head --totally-unknown foo.txt`, "head"},
		{`tail --totally-unknown foo.txt`, "tail"},
		{`wc --totally-unknown foo.txt`, "wc"},
	} {
		runner.extCalls = nil
		r := eng.Run(context.Background(), tc.cmd, types.RunOptions{Cwd: dir})
		if r.ExitCode == 0 || !r.Fallback || len(runner.extCalls) != 1 || runner.extCalls[0].name != tc.want {
			t.Fatalf("fail-closed check failed for %q: res=%+v calls=%+v", tc.cmd, r, runner.extCalls)
		}
	}

	// With nil runner, unknown flag still fails closed with non-zero exit & clear explanation.
	engNil := NewEngine(nil, nil, nil, nil)
	defer engNil.Close()
	rNil := engNil.Run(context.Background(), `rg --totally-unknown-flag foo`, types.RunOptions{Cwd: dir})
	if rNil.ExitCode == 0 || !rNil.Fallback || !strings.Contains(rNil.Stderr, "unsupported flag") {
		t.Fatalf("nil-runner fail-closed failed: %+v", rNil)
	}

	// Also verify NoBuiltin skips Tier-0 and delegates cleanly.
	runner.extCalls = nil
	resNB := eng.Run(context.Background(), `cat foo.txt`, types.RunOptions{
		Cwd:       dir,
		NoBuiltin: map[string]bool{"cat": true},
	})
	if len(runner.extCalls) != 1 || runner.extCalls[0].name != "cat" {
		t.Fatalf("expected NoBuiltin to delegate cat externally, got calls=%+v res=%+v", runner.extCalls, resNB)
	}
}

func TestRootFenceEnforcement(t *testing.T) {
	outer := t.TempDir()
	escapeFile := filepath.Join(outer, "escape.txt")
	if err := os.WriteFile(escapeFile, []byte("SECRET_OUTSIDE_ROOT\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	root := filepath.Join(outer, "workspace", "project")
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	insideFile := filepath.Join(root, "inside.txt")
	if err := os.WriteFile(insideFile, []byte("SAFE_INSIDE\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	eng := NewEngine(&mockRunner{}, nil, nil, nil)
	defer eng.Close()

	ctx := context.Background()
	opts := types.RunOptions{
		Cwd:  root,
		Root: root,
	}

	// Reading inside root succeeds.
	rOK := eng.Run(ctx, `cat inside.txt`, opts)
	if rOK.ExitCode != 0 || rOK.Stdout != "SAFE_INSIDE\n" {
		t.Fatalf("cat inside root failed: %+v", rOK)
	}

	// cat ../../escape.txt must fail with clear fence error.
	rCat := eng.Run(ctx, `cat ../../escape.txt`, opts)
	if rCat.ExitCode == 0 {
		t.Fatalf("expected cat ../../escape.txt to fail outside --root, got %+v", rCat)
	}
	if !strings.Contains(rCat.Stderr, "fence") {
		t.Fatalf("expected clear fence error on stderr, got %q", rCat.Stderr)
	}

	// cd .. outside root must fail with non-zero exit code & clear fence error.
	rCD := eng.Run(ctx, `cd ..`, opts)
	if rCD.ExitCode == 0 {
		t.Fatalf("expected cd .. to fail outside --root, got %+v", rCD)
	}
	if !strings.Contains(rCD.Stderr, "fence") {
		t.Fatalf("expected clear fence error for cd .., got %q", rCD.Stderr)
	}

	// cd into subdir and back to root is allowed.
	rCDSub := eng.Run(ctx, `cd sub && cd .. && cat inside.txt`, opts)
	if rCDSub.ExitCode != 0 || rCDSub.Stdout != "SAFE_INSIDE\n" {
		t.Fatalf("cd inside root failed: %+v", rCDSub)
	}

	// Shell redirect > ../../pwn.txt must also be blocked by OpenHandler fence.
	rRedir := eng.Run(ctx, `echo hacked > ../../pwn.txt`, opts)
	if rRedir.ExitCode == 0 {
		t.Fatalf("expected redirect outside root to fail, got %+v", rRedir)
	}
	if !strings.Contains(rRedir.Stderr, "fence") {
		t.Fatalf("expected clear fence error on redirect stderr, got %q", rRedir.Stderr)
	}
	if _, err := os.Stat(filepath.Join(outer, "pwn.txt")); err == nil {
		t.Fatal("redirect created file outside --root fence!")
	}
}

func TestWriteBarrierOnRedirectionAndWarmShell(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "state.txt")
	if err := os.WriteFile(f, []byte("old-value\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	runner := &mockRunner{}
	eng := NewEngine(runner, nil, nil, nil)
	defer eng.Close()

	ctx := context.Background()
	opts := types.RunOptions{Cwd: dir}

	// Prime cache.
	r1 := eng.Run(ctx, `cat state.txt`, opts)
	if r1.ExitCode != 0 || r1.Stdout != "old-value\n" {
		t.Fatalf("initial cat failed: %+v", r1)
	}
	epochBefore := eng.Stats()["epoch"].(uint64)

	// Redirect write + immediate read in same command must bump write barrier and return fresh data.
	r2 := eng.Run(ctx, `printf 'new-value\n' > state.txt && cat state.txt`, opts)
	if r2.ExitCode != 0 || r2.Stdout != "new-value\n" {
		t.Fatalf("redirect + cat failed: %+v", r2)
	}
	if eng.Stats()["epoch"].(uint64) <= epochBefore {
		t.Fatalf("expected epoch to bump after shell write redirection")
	}

	// Warm shell delegation must call ExecWarmShell and bump write barrier.
	epochBeforeWarm := eng.Stats()["epoch"].(uint64)
	rw := eng.Run(ctx, `Write-Output hi`, types.RunOptions{Cwd: dir, ShellKind: "powershell"})
	if rw.ExitCode != 0 || !strings.Contains(rw.Stdout, "warm:powershell:") {
		t.Fatalf("warm shell delegation failed: %+v", rw)
	}
	if len(runner.warmCalls) != 1 || runner.warmCalls[0].shellKind != "powershell" {
		t.Fatalf("expected 1 powershell warm call, got %+v", runner.warmCalls)
	}
	if eng.Stats()["epoch"].(uint64) <= epochBeforeWarm {
		t.Fatalf("expected epoch to bump after warm shell execution")
	}
}

func TestOutputFilterIntegration(t *testing.T) {
	dir := t.TempDir()
	flt := &mockFilter{}
	eng := NewEngine(&mockRunner{}, nil, flt, nil)
	defer eng.Close()

	res := eng.Run(context.Background(), `printf '0123456789abcdef'`, types.RunOptions{
		Cwd:       dir,
		MaxOutput: 8,
	})
	if res.ExitCode != 0 || res.Stdout != "01234567" || !res.Truncated || res.SpillPath != "spill.log" {
		t.Fatalf("expected output filter trim, got %+v", res)
	}

	// MaxOutput < 0 disables filter.
	resUnlim := eng.Run(context.Background(), `printf '0123456789abcdef'`, types.RunOptions{
		Cwd:       dir,
		MaxOutput: -1,
	})
	if resUnlim.Stdout != "0123456789abcdef" || resUnlim.Truncated {
		t.Fatalf("expected unlimited output when MaxOutput < 0, got %+v", resUnlim)
	}

	// MaxOutput == 0 defaults to 16384.
	_ = eng.Run(context.Background(), `echo hi`, types.RunOptions{Cwd: dir, MaxOutput: 0})
	if len(flt.maxSeen) < 2 || flt.maxSeen[len(flt.maxSeen)-1] != 16384 {
		t.Fatalf("expected default MaxOutput 16384, got %v", flt.maxSeen)
	}
}

func TestRunBatchParallelOrderAndCounts(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "tag.txt"), []byte("from-sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	eng := NewEngine(&mockRunner{}, nil, nil, nil)
	defer eng.Close()

	items := []types.BatchItem{
		{ID: "0", Command: `echo zero`},
		{ID: "1", Command: `echo $(( 6 * 7 ))`},
		{ID: "2", Command: `false`},
		{ID: "3", Command: `cat tag.txt`, Cwd: "sub", TimeoutMs: 5000},
		{ID: "4", Command: `printf 'x\ny\n' | wc -l`},
		{ID: "5", Command: `exit 3`},
	}

	batch := eng.RunBatch(context.Background(), items, types.RunOptions{Cwd: dir})
	if len(batch.Results) != len(items) {
		t.Fatalf("expected %d results, got %d", len(items), len(batch.Results))
	}
	if batch.Succeeded != 4 || batch.Failed != 2 {
		t.Fatalf("expected Succeeded=4 Failed=2, got Succeeded=%d Failed=%d", batch.Succeeded, batch.Failed)
	}

	// Verify exact ordering preserved.
	if batch.Results[0].Stdout != "zero\n" {
		t.Fatalf("item 0 mismatch: %+v", batch.Results[0])
	}
	if batch.Results[1].Stdout != "42\n" {
		t.Fatalf("item 1 mismatch: %+v", batch.Results[1])
	}
	if batch.Results[2].ExitCode != 1 {
		t.Fatalf("item 2 expected exit 1: %+v", batch.Results[2])
	}
	if batch.Results[3].Stdout != "from-sub\n" {
		t.Fatalf("item 3 per-item cwd mismatch: %+v", batch.Results[3])
	}
	if batch.Results[4].Stdout != "2\n" {
		t.Fatalf("item 4 mismatch: %+v", batch.Results[4])
	}
	if batch.Results[5].ExitCode != 3 {
		t.Fatalf("item 5 expected exit 3: %+v", batch.Results[5])
	}

	// Exercise worker pool > 16 workers preserving exact order across 24 items.
	many := make([]types.BatchItem, 24)
	for i := range many {
		many[i] = types.BatchItem{
			ID:      fmt.Sprintf("job-%d", i),
			Command: fmt.Sprintf("echo item-%d", i),
		}
	}
	bMany := eng.RunBatch(context.Background(), many, types.RunOptions{Cwd: dir})
	if bMany.Succeeded != 24 || bMany.Failed != 0 || len(bMany.Results) != 24 {
		t.Fatalf("24-item batch counts mismatch: %+v", bMany)
	}
	for i, r := range bMany.Results {
		want := fmt.Sprintf("item-%d\n", i)
		if r.Stdout != want {
			t.Fatalf("24-item batch index %d out of order: got %q want %q", i, r.Stdout, want)
		}
	}
}
