package shim

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"gofastsh/internal/shell"
	"gofastsh/internal/types"
	"gofastsh/internal/winproc"
)

func TestParseBashArgs_FlagsAndCommands(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		want    Invocation
		wantErr bool
	}{
		{
			name: "basic -c",
			args: []string{"-c", "echo hi"},
			want: Invocation{Command: "echo hi"},
		},
		{
			name: "combined -lc",
			args: []string{"-lc", "echo $((3 * 7))"},
			want: Invocation{Command: "echo $((3 * 7))"},
		},
		{
			name: "combined -ec",
			args: []string{"-ec", "false; echo no"},
			want: Invocation{Command: "false; echo no", ExitOnErr: true},
		},
		{
			name: "combined -elc",
			args: []string{"-elc", "echo ok"},
			want: Invocation{Command: "echo ok", ExitOnErr: true},
		},
		{
			name: "combined -ce",
			args: []string{"-ce", "false; echo no"},
			want: Invocation{Command: "false; echo no", ExitOnErr: true},
		},
		{
			name: "combined -euoc pipefail",
			args: []string{"-euoc", "pipefail", "false | true"},
			want: Invocation{
				Command:   "false | true",
				ExitOnErr: true,
				UnsetErr:  true,
				Pipefail:  true,
			},
		},
		{
			name: "-o pipefail -c",
			args: []string{"-o", "pipefail", "-c", "false | true"},
			want: Invocation{Command: "false | true", Pipefail: true},
		},
		{
			name: "toggle -e +e and -o pipefail +o pipefail",
			args: []string{"-e", "+e", "-o", "pipefail", "+o", "pipefail", "-o", "allexport", "-c", "echo ok"},
			want: Invocation{Command: "echo ok", Allexport: true},
		},
		{
			name: "long flags --noprofile --norc --login -c",
			args: []string{"--login", "--noprofile", "--norc", "--rcfile", "/dev/null", "-c", "pwd"},
			want: Invocation{Command: "pwd"},
		},
		{
			name: "end of options -- after -c",
			args: []string{"-c", "--", "echo hi"},
			want: Invocation{Command: "echo hi"},
		},
		{
			name: "positional args after -c",
			args: []string{"-c", "echo $1:$2", "_", "foo", "bar"},
			want: Invocation{
				Command:    "echo $1:$2",
				ScriptName: "_",
				ScriptArgs: []string{"foo", "bar"},
			},
		},
		{
			name: "positional args with dash-prefixed arg0",
			args: []string{"-c", "echo $1", "-e", "hello"},
			want: Invocation{
				Command:    "echo $1",
				ScriptName: "-e",
				ScriptArgs: []string{"hello"},
			},
		},
		{
			name: "--version",
			args: []string{"--version"},
			want: Invocation{PrintVersion: true},
		},
		{
			name: "--help",
			args: []string{"--help"},
			want: Invocation{PrintHelp: true},
		},
		{
			name: "-s stdin mode with args",
			args: []string{"-es", "one", "two words"},
			want: Invocation{
				FromStdin:  true,
				ExitOnErr:  true,
				ScriptArgs: []string{"one", "two words"},
				explicitS:  true,
			},
		},
		{
			name: "no args defaults to stdin",
			args: nil,
			want: Invocation{FromStdin: true},
		},
		{
			name:    "missing -c argument",
			args:    []string{"-c"},
			wantErr: true,
		},
		{
			name:    "missing -o argument",
			args:    []string{"-o"},
			wantErr: true,
		},
		{
			name:    "invalid -o option name",
			args:    []string{"-o", "definitely_not_a_bash_opt", "-c", "echo hi"},
			wantErr: true,
		},
		{
			name:    "unknown long option",
			args:    []string{"--bogus-flag", "-c", "echo hi"},
			wantErr: true,
		},
		{
			name:    "unknown short option",
			args:    []string{"-Z", "-c", "echo hi"},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseBashArgs(tc.args)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for args %v, got %+v", tc.args, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for args %v: %v", tc.args, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ParseBashArgs(%v)\ngot:  %+v\nwant: %+v", tc.args, got, tc.want)
			}
		})
	}
}

func TestParseBashArgs_ScriptFile(t *testing.T) {
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "sample.sh")
	// Include UTF-8 BOM and CRLF line endings to verify clean Windows normalization.
	raw := append([]byte{0xEF, 0xBB, 0xBF}, []byte("#!/usr/bin/env bash\r\necho \"$1:$2\"\r\n")...)
	if err := os.WriteFile(scriptPath, raw, 0o644); err != nil {
		t.Fatalf("write script: %v", err)
	}

	inv, err := ParseBashArgs([]string{"-e", "--", scriptPath, "alpha", "beta gamma"})
	if err != nil {
		t.Fatalf("ParseBashArgs script file: %v", err)
	}
	if !inv.ExitOnErr {
		t.Fatalf("expected ExitOnErr=true")
	}
	if inv.ScriptName != scriptPath {
		t.Fatalf("ScriptName = %q, want %q", inv.ScriptName, scriptPath)
	}
	if want := []string{"alpha", "beta gamma"}; !reflect.DeepEqual(inv.ScriptArgs, want) {
		t.Fatalf("ScriptArgs = %v, want %v", inv.ScriptArgs, want)
	}
	if wantCmd := "#!/usr/bin/env bash\necho \"$1:$2\"\n"; inv.Command != wantCmd {
		t.Fatalf("Command = %q, want %q", inv.Command, wantCmd)
	}

	// Non-existent script file must fail cleanly.
	if _, err := ParseBashArgs([]string{filepath.Join(dir, "missing.sh")}); err == nil {
		t.Fatalf("expected error for missing script file")
	}
	// Directory path must fail cleanly.
	if _, err := ParseBashArgs([]string{dir}); err == nil {
		t.Fatalf("expected error for directory script path")
	}
}

func TestBuildScript_EmptySkipsPreamble(t *testing.T) {
	inv := Invocation{
		ExitOnErr:  true,
		UnsetErr:   true,
		Pipefail:   true,
		ScriptArgs: []string{"a", "b"},
	}
	if got := BuildScript(inv, "   \n\t "); got != "   \n\t " {
		t.Fatalf("BuildScript on whitespace should not inject preamble, got %q", got)
	}
}

func newTestStack(t *testing.T) (*winproc.Runner, *shell.Engine) {
	t.Helper()
	runner := winproc.NewRunner()
	eng := shell.NewEngine(runner, nil, nil, nil)
	t.Cleanup(func() {
		_ = eng.Close()
		_ = runner.Close()
	})
	return runner, eng
}

func TestExecute_EndToEnd(t *testing.T) {
	runner, eng := newTestStack(t)
	ctx := context.Background()

	t.Run("arithmetic -lc exact stdout zero pollution", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := Execute(ctx, []string{"-lc", "echo $((3 * 7))"}, nil, &out, &errBuf, eng, runner)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, errBuf.String())
		}
		if out.String() != "21\n" {
			t.Fatalf("stdout = %q, want %q", out.String(), "21\n")
		}
		if errBuf.String() != "" {
			t.Fatalf("stderr = %q, want empty (no banner pollution)", errBuf.String())
		}
	})

	t.Run("verbatim stderr without injected newline", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := Execute(ctx, []string{"-c", "printf 'raw_out'; printf 'raw_err' >&2"}, nil, &out, &errBuf, eng, runner)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if out.String() != "raw_out" {
			t.Fatalf("stdout = %q, want %q", out.String(), "raw_out")
		}
		if errBuf.String() != "raw_err" {
			t.Fatalf("stderr = %q, want %q", errBuf.String(), "raw_err")
		}
	})

	t.Run("unlimited output not truncated", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		// Emit >24 KiB (well over Engine's 16 KiB default) to verify MaxOutput=-1 and filter=nil.
		cmd := `s="0123456789abcdef0123456789abcdef"; s="$s$s$s$s"; s="$s$s$s$s"; s="$s$s$s$s"; s="$s$s$s$s"; s="$s$s$s$s"; printf '%s' "$s"`
		code := Execute(ctx, []string{"-c", cmd}, nil, &out, &errBuf, eng, runner)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, errBuf.String())
		}
		if out.Len() != 32768 {
			t.Fatalf("stdout length = %d, want 32768 (must not truncate)", out.Len())
		}
		if strings.Contains(out.String(), "gofastsh") || errBuf.Len() != 0 {
			t.Fatalf("unexpected banner or stderr: stderr=%q", errBuf.String())
		}
	})

	t.Run("-e errexit aborts before second command", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := Execute(ctx, []string{"-e", "-c", "false; echo should_not_run"}, nil, &out, &errBuf, eng, runner)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if out.String() != "" {
			t.Fatalf("stdout = %q, want empty", out.String())
		}
	})

	t.Run("-o pipefail catches pipeline failure", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := Execute(ctx, []string{"-o", "pipefail", "-c", "false | true"}, nil, &out, &errBuf, eng, runner)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1 (stderr=%q)", code, errBuf.String())
		}
	})

	t.Run("-euoc pipefail combined short flags", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := Execute(ctx, []string{"-euoc", "pipefail", "false | true; echo unreachable"}, nil, &out, &errBuf, eng, runner)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if out.String() != "" {
			t.Fatalf("stdout = %q, want empty", out.String())
		}
	})

	t.Run("-u nounset rejects unset variable", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := Execute(ctx, []string{"-u", "-c", `echo "$GOFASTSH_UNSET_VAR_TEST_XYZ"`}, nil, &out, &errBuf, eng, runner)
		if code == 0 {
			t.Fatalf("expected non-zero exit code for unset variable under -u")
		}
		if out.String() != "" {
			t.Fatalf("stdout = %q, want empty", out.String())
		}
	})

	t.Run("positional args with spaces and shell metacharacters", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := Execute(ctx, []string{"-c", `echo "$1|$2"`, "_", "hello", "world space"}, nil, &out, &errBuf, eng, runner)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, errBuf.String())
		}
		if out.String() != "hello|world space\n" {
			t.Fatalf("stdout = %q, want %q", out.String(), "hello|world space\n")
		}

		// Verify single-quote escaping prevents command substitution / variable expansion.
		out.Reset()
		errBuf.Reset()
		code = Execute(ctx, []string{"-c", `printf '%s|%s|%s' "$#" "$1" "$2"`, "_", "it's $(echo nope)", "$HOME"}, nil, &out, &errBuf, eng, runner)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, errBuf.String())
		}
		if want := "2|it's $(echo nope)|$HOME"; out.String() != want {
			t.Fatalf("stdout = %q, want %q", out.String(), want)
		}
	})

	t.Run("script file execution with positional args", func(t *testing.T) {
		dir := t.TempDir()
		scriptPath := filepath.Join(dir, "greet.sh")
		body := "#!/bin/sh\r\nprintf 'args=%s:%s:%s\\n' \"$#\" \"$1\" \"$2\"\r\n"
		if err := os.WriteFile(scriptPath, []byte(body), 0o644); err != nil {
			t.Fatalf("write script: %v", err)
		}

		var out, errBuf bytes.Buffer
		code := Execute(ctx, []string{scriptPath, "first", "second item"}, nil, &out, &errBuf, eng, runner)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, errBuf.String())
		}
		if want := "args=2:first:second item\n"; out.String() != want {
			t.Fatalf("stdout = %q, want %q", out.String(), want)
		}
		if errBuf.String() != "" {
			t.Fatalf("stderr = %q, want empty", errBuf.String())
		}
	})

	t.Run("stdin -s execution with positional args", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		in := strings.NewReader("echo \"from_stdin:$1:$2\"\r\n")
		code := Execute(ctx, []string{"-s", "alpha", "beta space"}, in, &out, &errBuf, eng, runner)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, errBuf.String())
		}
		if want := "from_stdin:alpha:beta space\n"; out.String() != want {
			t.Fatalf("stdout = %q, want %q", out.String(), want)
		}
	})

	t.Run("piped stdin with no args", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		in := strings.NewReader("echo $((6 * 7))\n")
		code := Execute(ctx, nil, in, &out, &errBuf, eng, runner)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, errBuf.String())
		}
		if out.String() != "42\n" {
			t.Fatalf("stdout = %q, want %q", out.String(), "42\n")
		}
	})

	t.Run("--version format", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := Execute(ctx, []string{"--version"}, nil, &out, &errBuf, eng, runner)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		want := "GNU bash, version 5.2.0(1)-release (gofastsh-shim windows/amd64)\n"
		if out.String() != want {
			t.Fatalf("stdout = %q, want %q", out.String(), want)
		}
		if errBuf.String() != "" {
			t.Fatalf("stderr = %q, want empty", errBuf.String())
		}
	})

	t.Run("--help exits 0 with usage", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := Execute(ctx, []string{"--help"}, nil, &out, &errBuf, eng, runner)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if !strings.Contains(out.String(), "GOFASTSH_ROOT") {
			t.Fatalf("help output missing expected env var docs: %q", out.String())
		}
	})

	t.Run("missing script file returns exit 127", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := Execute(ctx, []string{filepath.Join(t.TempDir(), "does_not_exist.sh")}, nil, &out, &errBuf, eng, runner)
		if code != 127 {
			t.Fatalf("exit code = %d, want 127 (stderr=%q)", code, errBuf.String())
		}
		if errBuf.Len() == 0 {
			t.Fatalf("expected error message on stderr")
		}
	})
}

func TestExecute_RootFenceEnforcement(t *testing.T) {
	runner, eng := newTestStack(t)
	ctx := context.Background()

	outer := t.TempDir()
	rootDir := filepath.Join(outer, "workspace")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatalf("mkdir root: %v", err)
	}
	insideFile := filepath.Join(rootDir, "inside.txt")
	if err := os.WriteFile(insideFile, []byte("inside-ok\n"), 0o644); err != nil {
		t.Fatalf("write inside: %v", err)
	}
	outsideFile := filepath.Join(outer, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret\n"), 0o644); err != nil {
		t.Fatalf("write outside: %v", err)
	}

	t.Setenv("GOFASTSH_ROOT", rootDir)

	// Reading inside GOFASTSH_ROOT succeeds cleanly.
	var out, errBuf bytes.Buffer
	code := Execute(ctx, []string{"-c", "cat inside.txt"}, nil, &out, &errBuf, eng, runner)
	if code != 0 {
		t.Fatalf("inside read failed: code=%d stderr=%q", code, errBuf.String())
	}
	if out.String() != "inside-ok\n" {
		t.Fatalf("inside stdout = %q, want %q", out.String(), "inside-ok\n")
	}

	// Escaping via relative parent traversal must be blocked.
	out.Reset()
	errBuf.Reset()
	code = Execute(ctx, []string{"-c", "cat ../secret.txt"}, nil, &out, &errBuf, eng, runner)
	if code == 0 {
		t.Fatalf("expected GOFASTSH_ROOT to block ../secret.txt, got stdout=%q", out.String())
	}
	if strings.Contains(out.String(), "top-secret") {
		t.Fatalf("secret leaked through root fence!")
	}

	// Escaping via cd .. must also be blocked.
	out.Reset()
	errBuf.Reset()
	code = Execute(ctx, []string{"-c", "cd .."}, nil, &out, &errBuf, eng, runner)
	if code == 0 {
		t.Fatalf("expected GOFASTSH_ROOT to block cd ..")
	}

	// Running a script file outside GOFASTSH_ROOT must also be blocked.
	outsideScript := filepath.Join(outer, "escape.sh")
	if err := os.WriteFile(outsideScript, []byte("echo escaped\n"), 0o644); err != nil {
		t.Fatalf("write outside script: %v", err)
	}
	out.Reset()
	errBuf.Reset()
	code = Execute(ctx, []string{outsideScript}, nil, &out, &errBuf, eng, runner)
	if code == 0 {
		t.Fatalf("expected GOFASTSH_ROOT to block outside script file")
	}
	if strings.Contains(out.String(), "escaped") {
		t.Fatalf("outside script should never have executed")
	}
}

func TestBuildRunOptionsFromEnv(t *testing.T) {
	t.Setenv("GOFASTSH_ROOT", "")
	t.Setenv("GOFASTSH_SANDBOX", "true")
	t.Setenv("GOFASTSH_SANDBOX_NET", "1")
	t.Setenv("GOFASTSH_FALLBACK_ENCODING", "gbk")
	t.Setenv("GOFASTSH_TIMEOUT_MS", "90000")
	t.Setenv("GOFASTSH_NO_BUILTIN", "grep, Cat")

	opts := buildRunOptionsFromEnv()
	if opts.MaxOutput != -1 {
		t.Fatalf("MaxOutput = %d, want -1", opts.MaxOutput)
	}
	if !opts.Sandbox || !opts.SandboxAllowNet {
		t.Fatalf("expected Sandbox=true and SandboxAllowNet=true, got %+v", opts)
	}
	if opts.FallbackEnc != "gbk" {
		t.Fatalf("FallbackEnc = %q, want %q", opts.FallbackEnc, "gbk")
	}
	if opts.Timeout != 90*time.Second {
		t.Fatalf("Timeout = %v, want 90s", opts.Timeout)
	}
	if !opts.NoBuiltin["grep"] || !opts.NoBuiltin["cat"] || len(opts.NoBuiltin) != 2 {
		t.Fatalf("NoBuiltin = %v, want {grep, cat}", opts.NoBuiltin)
	}

	// Default timeout must be 10m when GOFASTSH_TIMEOUT_MS is unset.
	t.Setenv("GOFASTSH_TIMEOUT_MS", "")
	t.Setenv("GOFASTSH_NO_BUILTIN", "*")
	opts2 := buildRunOptionsFromEnv()
	if opts2.Timeout != 10*time.Minute {
		t.Fatalf("default Timeout = %v, want 10m", opts2.Timeout)
	}
	if !opts2.NoBuiltin["*"] {
		t.Fatalf("expected wildcard NoBuiltin, got %v", opts2.NoBuiltin)
	}
}

type spyRunner struct {
	calledName string
	calledArgs []string
	calledOpts types.RunOptions
	res        types.RunResult
}

func (s *spyRunner) ExecExternal(_ context.Context, name string, args []string, opts types.RunOptions) types.RunResult {
	s.calledName = name
	s.calledArgs = append([]string(nil), args...)
	s.calledOpts = opts
	return s.res
}

func (s *spyRunner) ExecWarmShell(_ context.Context, _ string, _ string, _ types.RunOptions) types.RunResult {
	return types.RunResult{}
}
func (s *spyRunner) DecodeBytes(raw []byte, _ string) (string, string) { return string(raw), "utf-8" }
func (s *spyRunner) ListSessions() []types.SessionInfo                 { return nil }
func (s *spyRunner) KillSession(string) error                          { return nil }
func (s *spyRunner) Close() error                                      { return nil }

func TestExecute_PassthroughEscapeHatch(t *testing.T) {
	if winproc.DetectGitBash() == "" {
		t.Skip("Git Bash not installed on this machine; skipping passthrough delegation test")
	}

	t.Setenv("GOFASTSH_SHIM_PASSTHROUGH", "1")
	spy := &spyRunner{
		res: types.RunResult{
			ExitCode: 7,
			Stdout:   "from-gitbash\n",
			Stderr:   "warn\n",
		},
	}

	var out, errBuf bytes.Buffer
	origArgs := []string{"-lc", "echo passthrough"}
	code := Execute(context.Background(), origArgs, nil, &out, &errBuf, nil, spy)
	if code != 7 {
		t.Fatalf("exit code = %d, want 7", code)
	}
	if spy.calledName != winproc.DetectGitBash() {
		t.Fatalf("calledName = %q, want %q", spy.calledName, winproc.DetectGitBash())
	}
	if !reflect.DeepEqual(spy.calledArgs, origArgs) {
		t.Fatalf("calledArgs = %v, want %v", spy.calledArgs, origArgs)
	}
	if out.String() != "from-gitbash\n" || errBuf.String() != "warn\n" {
		t.Fatalf("unexpected outputs: stdout=%q stderr=%q", out.String(), errBuf.String())
	}
}

func TestShouldDelegateToGitBash(t *testing.T) {
	shouldFallback := []string{
		`diff <(echo a) <(echo b)`,
		`cat <(printf 'hello\n')`,
		`echo hi > >(cat)`,
		`mapfile -t arr < file.txt`,
		`source ~/.bashrc && node -v`,
		`. ~/.bash_profile`,
		`jobs -l`,
		`shopt -s extglob; ls !(*.txt)`,
	}
	for _, cmd := range shouldFallback {
		if !shouldDelegateToGitBash(cmd) {
			t.Errorf("expected shouldDelegateToGitBash(%q) = true, got false", cmd)
		}
	}

	shouldStayFast := []string{
		`echo $((6 * 7))`,
		`cat go.mod | wc -l`,
		`rg -n "func " internal | head -n 5`,
		`for i in 1 2 3; do echo $i; done`,
		`printf 'a\nb\n' | sed 's/a/A/'`,
	}
	for _, cmd := range shouldStayFast {
		if shouldDelegateToGitBash(cmd) {
			t.Errorf("expected shouldDelegateToGitBash(%q) = false (keep fast path), got true", cmd)
		}
	}
}

func TestExecute_FailClosedBashFallbackAndParentStdin(t *testing.T) {
	if winproc.DetectGitBash() == "" {
		t.Skip("Git Bash not installed; skipping live Git Bash fallback tests")
	}

	runner, eng := newTestStack(t)
	ctx := context.Background()

	// 1. Process substitution <(...) transparently delegates to real Git Bash and succeeds!
	var out, errBuf bytes.Buffer
	code := Execute(ctx, []string{"-c", `cat <(echo "proc_subst_ok")`}, nil, &out, &errBuf, eng, runner)
	if code != 0 || strings.TrimSpace(out.String()) != "proc_subst_ok" {
		t.Fatalf("process substitution fallback failed: code=%d stdout=%q stderr=%q", code, out.String(), errBuf.String())
	}

	// 2. Parent *os.File stdin is NOT stolen by an earlier non-stdin command in a sequence.
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = pw.WriteString("preserved-stdin\n")
	_ = pw.Close()
	defer pr.Close()

	out.Reset()
	errBuf.Reset()
	code = Execute(ctx, []string{"-c", `cmd /d /c echo ignored >/dev/null; cat`}, pr, &out, &errBuf, eng, runner)
	if code != 0 || out.String() != "preserved-stdin\n" {
		t.Fatalf("parent stdin preservation failed: code=%d stdout=%q stderr=%q", code, out.String(), errBuf.String())
	}

	// 3. $0 defaults to /usr/bin/bash (never gosh) and respects explicit arg0 after -c <cmd> <arg0>.
	out.Reset()
	errBuf.Reset()
	code = Execute(ctx, []string{"-c", `printf '%s|%s|%s\n' "$0" "$BASH_VERSION" "${BASH_VERSINFO[0]}"`}, nil, &out, &errBuf, eng, runner)
	if code != 0 || out.String() != "/usr/bin/bash|5.2.0(1)-release|5\n" {
		t.Fatalf("default $0 / BASH vars failed: code=%d stdout=%q stderr=%q", code, out.String(), errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	code = Execute(ctx, []string{"-c", `printf '%s|%s\n' "$0" "$1"`, "my-custom-name", "arg-one"}, nil, &out, &errBuf, eng, runner)
	if code != 0 || out.String() != "my-custom-name|arg-one\n" {
		t.Fatalf("explicit arg0 $0 failed: code=%d stdout=%q stderr=%q", code, out.String(), errBuf.String())
	}
}

func TestEngineAndShimDelegateParityAndNoDuplicateStderr(t *testing.T) {
	runner, eng := newTestStack(t)
	ctx := context.Background()

	samples := []string{
		`diff <(echo a) <(echo b)`,
		`cat <(printf 'hello\n')`,
		`echo hi > >(cat)`,
		`mapfile -t arr < file.txt`,
		`source ~/.bashrc && node -v`,
		`jobs -l`,
		`shopt -s extglob; ls !(*.txt)`,
		`echo $((6 * 7))`,
		`for i in 1 2 3; do echo $i; done`,
		`exec 3>out.txt; echo hi >&3; exec 3>&-`,
	}
	for _, s := range samples {
		if gotEng, gotShim := eng.ShouldDelegateToGitBash(s, "/usr/bin/bash"), shouldDelegateToGitBash(s); gotEng != gotShim {
			t.Errorf("delegation mismatch for %q: Engine=%v shim=%v", s, gotEng, gotShim)
		}
	}

	// Non-timeout fatal runtime error streamed by Engine.Run must appear ONLY ONCE on stderr.
	var out, errBuf bytes.Buffer
	// Exceeding maxCallDepth triggers a fatal mvdan/sh runtime error written directly to errSink.
	code := Execute(ctx, []string{"-c", `f() { f; }; f`}, nil, &out, &errBuf, eng, runner)
	if code == 0 {
		t.Fatalf("expected non-zero exit code for infinite recursion")
	}
	errStr := errBuf.String()
	if strings.Count(errStr, "maximum nesting level exceeded") != 1 {
		t.Fatalf("expected fatal error message exactly ONCE on stderr, got:\n%s", errStr)
	}
}
