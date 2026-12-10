//go:build windows

package shell

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gofastsh/internal/fence"
	"gofastsh/internal/types"
	"gofastsh/internal/winproc"
)

func TestEngine_WindowsGitBashCompatSuite(t *testing.T) {
	if winproc.DetectGitBash() == "" {
		t.Skip("Git Bash not installed; skipping Windows Git Bash compat integration tests")
	}

	runner := winproc.NewRunner()
	defer runner.Close()
	eng := NewEngine(runner, nil, nil, nil)
	defer eng.Close()

	dir := t.TempDir()
	ctx := context.Background()
	baseOpts := types.RunOptions{Cwd: dir, Timeout: 15 * time.Second}

	t.Run("builtin to external pipe stdin (grep | sed)", func(t *testing.T) {
		res := eng.Run(ctx, `printf 'alpha\nbeta\ngamma\n' | grep beta | sed 's/beta/BETA/'`, baseOpts)
		if res.ExitCode != 0 || res.Stdout != "BETA\n" {
			t.Fatalf("pipe grep|sed failed: %+v", res)
		}
	})

	t.Run("external heredoc stdin (sed << EOF)", func(t *testing.T) {
		cmd := "sed 's/foo/BAR/g' << 'EOF'\nfoo 1\nhello foo\nEOF"
		res := eng.Run(ctx, cmd, baseOpts)
		if res.ExitCode != 0 || res.Stdout != "BAR 1\nhello BAR\n" {
			t.Fatalf("heredoc to external sed failed: %+v", res)
		}
	})

	t.Run("builtin fail-closed fallback preserves piped stdin (grep -P)", func(t *testing.T) {
		res := eng.Run(ctx, `printf 'foo123\nbar\nbaz456\n' | grep -P '\d+'`, baseOpts)
		if res.ExitCode != 0 || res.Stdout != "foo123\nbaz456\n" {
			t.Fatalf("grep -P fallback lost stdin: %+v", res)
		}
		if !res.Fallback {
			t.Fatalf("expected Fallback=true for grep -P")
		}
	})

	t.Run("core Unix utilities from Git usr/bin beat System32", func(t *testing.T) {
		cmd := `mkdir -p sub/a && printf 'c\na\nb\na\n' > sub/a/list.txt && sort -u sub/a/list.txt | tr '\n' ',' && echo "" && find sub -name '*.txt' && rm -rf sub`
		res := eng.Run(ctx, cmd, baseOpts)
		if res.ExitCode != 0 {
			t.Fatalf("unix utils failed: exit=%d stdout=%q stderr=%q err=%q", res.ExitCode, res.Stdout, res.Stderr, res.Error)
		}
		if !strings.Contains(res.Stdout, "a,b,c,") || !strings.Contains(res.Stdout, "list.txt") {
			t.Fatalf("unexpected unix utils output: %q", res.Stdout)
		}
	})

	t.Run("awk and cut pipeline", func(t *testing.T) {
		res := eng.Run(ctx, `printf 'k1:10\nk2:25\n' | awk -F: '{sum+=$2} END{print sum}'`, baseOpts)
		if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "35" {
			t.Fatalf("awk pipeline failed: %+v", res)
		}
	})

	t.Run("infinite external producer piped to head exits promptly (yes | head -n 5)", func(t *testing.T) {
		start := time.Now()
		res := eng.Run(ctx, `yes | head -n 5`, baseOpts)
		elapsed := time.Since(start)
		if elapsed > 3*time.Second {
			t.Fatalf("yes | head -n 5 hung too long: %v", elapsed)
		}
		if res.ExitCode != 0 {
			t.Fatalf("yes | head -n 5 exit=%d stderr=%q", res.ExitCode, res.Stderr)
		}
		if res.Stdout != "y\ny\ny\ny\ny\n" {
			t.Fatalf("yes | head -n 5 stdout=%q, want 5 y lines", res.Stdout)
		}
	})

	t.Run("MSYS2 paths /d/... and /tmp/... and HOME and /dev/stderr", func(t *testing.T) {
		sub := filepath.Join(dir, "msys_sub")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		vol := strings.ToLower(string(sub[0]))
		msysSub := "/" + vol + filepath.ToSlash(sub[2:])
		tmpName := "gofastsh_compat_tmp_test.txt"
		defer os.Remove(filepath.Join(os.TempDir(), tmpName))

		cmd := `cd "` + msysSub + `" && pwd && printf 'msys-ok\n' > /tmp/` + tmpName + ` && test -f /tmp/` + tmpName + ` && cat /tmp/` + tmpName + ` && test -n "$HOME" && echo "err-msg" > /dev/stderr`
		res := eng.Run(ctx, cmd, baseOpts)
		if res.ExitCode != 0 {
			t.Fatalf("MSYS2 paths test failed: exit=%d stdout=%q stderr=%q err=%q", res.ExitCode, res.Stdout, res.Stderr, res.Error)
		}
		if !strings.Contains(res.Stdout, "msys-ok") {
			t.Fatalf("missing msys-ok in stdout: %q", res.Stdout)
		}
		if !strings.Contains(res.Stderr, "err-msg") {
			t.Fatalf("missing /dev/stderr output: %q", res.Stderr)
		}
	})

	t.Run("export PATH with POSIX colon and #! shebang execution", func(t *testing.T) {
		binDir := filepath.Join(dir, "custom_bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		toolPath := filepath.Join(binDir, "hello-shebang")
		if err := os.WriteFile(toolPath, []byte("#!/bin/sh\necho \"hi-from-shebang:$1\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		res := eng.Run(ctx, `export PATH="./custom_bin:$PATH"; hello-shebang world`, baseOpts)
		if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "hi-from-shebang:world" {
			t.Fatalf("export PATH + shebang failed: %+v", res)
		}
	})

	t.Run("dollar-0, Bash identity vars, [[ ]] paths, and POSIX pwd/PWD/HOME", func(t *testing.T) {
		tmpName := "gofastsh_double_bracket_test.txt"
		tmpFile := filepath.Join(os.TempDir(), tmpName)
		if err := os.WriteFile(tmpFile, []byte("ok\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(tmpFile)

		sub := filepath.Join(dir, "posix_sub")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		vol := strings.ToLower(string(sub[0]))
		wantPosixSub := "/" + vol + filepath.ToSlash(sub[2:])

		cmd := strings.Join([]string{
			`printf '0=%s\n' "$0"`,
			`printf 'BASH=%s\n' "$BASH"`,
			`printf 'BASH_VERSION=%s\n' "$BASH_VERSION"`,
			`printf 'BASH_VERSINFO=%s.%s\n' "${BASH_VERSINFO[0]}" "${BASH_VERSINFO[1]}"`,
			`printf 'OSTYPE=%s\n' "$OSTYPE"`,
			`printf 'HOSTTYPE=%s\n' "$HOSTTYPE"`,
			`printf 'MACHTYPE=%s\n' "$MACHTYPE"`,
			`printf 'MSYSTEM=%s\n' "$MSYSTEM"`,
			`printf 'SHELL=%s\n' "$SHELL"`,
			`printf 'SHLVL=%s\n' "$SHLVL"`,
			`printf 'UID=%s\n' "$UID"`,
			`printf 'EUID=%s\n' "$EUID"`,
			`printf 'HOSTNAME=%s\n' "$HOSTNAME"`,
			`printf 'HOME=%s\n' "$HOME"`,
			`printf 'TILDE=%s\n' ~`,
			`cd "` + wantPosixSub + `"`,
			`printf 'pwd=%s\n' "$(pwd)"`,
			`printf 'pwdP=%s\n' "$(pwd -P)"`,
			`printf 'PWD=%s\n' "$PWD"`,
			`[[ -f /tmp/` + tmpName + ` ]] && [[ -r /tmp/` + tmpName + ` ]] && [[ -w /tmp/` + tmpName + ` ]] && echo 'DB_TMP_OK'`,
			`[[ -d "` + wantPosixSub + `" ]] && echo 'DB_POSIX_DIR_OK'`,
			`[[ -d "$HOME" ]] && [[ -d ~ ]] && echo 'DB_HOME_OK'`,
			`[[ -f 'C:\Windows\System32\cmd.exe' ]] && [[ -f /c/Windows/System32/cmd.exe ]] && [[ -x /c/Windows/System32/cmd.exe ]] && echo 'DB_WIN_AND_POSIX_OK'`,
			`[[ -x "$BASH" ]] && [[ -f /usr/bin/bash ]] && [[ -x /bin/sh ]] && echo 'DB_MSYS_BIN_OK'`,
			`[[ -e /dev/null ]] && [[ -c /dev/null ]] && echo 'DB_DEVNULL_OK'`,
			`cd /tmp && printf 'tmpPwd=%s\n' "$(pwd)"`,
			`cd '` + sub + `' && printf 'winCD=%s\n' "$(pwd)"`,
			`cd - >/dev/null && printf 'cdDash=%s\n' "$(pwd)"`,
		}, "\n")

		res := eng.Run(ctx, cmd, baseOpts)
		if res.ExitCode != 0 {
			t.Fatalf("identity/posix/[[ ]] test failed: exit=%d stdout=%q stderr=%q err=%q", res.ExitCode, res.Stdout, res.Stderr, res.Error)
		}
		out := res.Stdout
		if strings.Contains(out, "0=gosh") {
			t.Fatalf("$0 must never be gosh: %s", out)
		}
		if strings.Contains(out, "UID=-1") || strings.Contains(out, "EUID=-1") {
			t.Fatalf("UID/EUID must not be -1: %s", out)
		}
		for _, want := range []string{
			"0=/usr/bin/bash\n",
			"BASH=/usr/bin/bash\n",
			"BASH_VERSION=5.2.0(1)-release\n",
			"BASH_VERSINFO=5.2\n",
			"OSTYPE=msys\n",
			"HOSTTYPE=x86_64\n",
			"MACHTYPE=x86_64-pc-msys\n",
			"pwd=" + wantPosixSub + "\n",
			"pwdP=" + wantPosixSub + "\n",
			"PWD=" + wantPosixSub + "\n",
			"tmpPwd=/tmp\n",
			"winCD=" + wantPosixSub + "\n",
			"cdDash=/tmp\n",
			"DB_TMP_OK\n",
			"DB_POSIX_DIR_OK\n",
			"DB_HOME_OK\n",
			"DB_WIN_AND_POSIX_OK\n",
			"DB_MSYS_BIN_OK\n",
			"DB_DEVNULL_OK\n",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing expected line %q in output:\n%s", want, out)
			}
		}
		// Verify $HOME and ~ are POSIX-style (/c/...), NOT Windows backslashes.
		for _, ln := range strings.Split(out, "\n") {
			if strings.HasPrefix(ln, "HOME=") || strings.HasPrefix(ln, "TILDE=") {
				val := strings.SplitN(ln, "=", 2)[1]
				if !strings.HasPrefix(val, "/") || strings.Contains(val, `\`) {
					t.Errorf("expected POSIX path for %s, got %q", ln, val)
				}
			}
		}
	})

	t.Run("PIPESTATUS across pipelines, pipefail, negation, and simple commands", func(t *testing.T) {
		cmd := strings.Join([]string{
			`true | false | (exit 7); printf 'P1=%s|%s\n' "$?" "${PIPESTATUS[*]}"`,
			`false; printf 'P2=%s\n' "${PIPESTATUS[0]}"`,
			`(set -o pipefail; (exit 2) | (exit 5) | true; printf 'P3=%s|%s\n' "$?" "${PIPESTATUS[*]}")`,
			`! (exit 3) | true; printf 'P4=%s|%s\n' "$?" "${PIPESTATUS[*]}"`,
		}, "\n")
		res := eng.Run(ctx, cmd, baseOpts)
		if res.ExitCode != 0 {
			t.Fatalf("PIPESTATUS failed: exit=%d stdout=%q stderr=%q err=%q", res.ExitCode, res.Stdout, res.Stderr, res.Error)
		}
		for _, want := range []string{
			"P1=7|0 1 7\n",
			"P2=1\n",
			"P3=5|2 5 0\n",
			"P4=1|3 0\n",
		} {
			if !strings.Contains(res.Stdout, want) {
				t.Errorf("missing %q in PIPESTATUS output:\n%s", want, res.Stdout)
			}
		}
	})

	t.Run("BASH_SOURCE stack in source, nested source, and sourced functions", func(t *testing.T) {
		sub2 := filepath.Join(dir, "sub2.sh")
		sub1 := filepath.Join(dir, "sub1.sh")
		mainSh := filepath.Join(dir, "main.sh")
		if err := os.WriteFile(sub2, []byte("printf 'SUB2=%s|%s|%s\n' \"${BASH_SOURCE[0]}\" \"${BASH_SOURCE[1]}\" \"${BASH_SOURCE[2]}\"\nlib_fn() { printf 'FN=%s|%s\n' \"${BASH_SOURCE[0]}\" \"${BASH_SOURCE[1]}\"; }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(sub1, []byte("printf 'SUB1_BEFORE=%s|%s\n' \"${BASH_SOURCE[0]}\" \"${BASH_SOURCE[1]}\"\nsource ./sub2.sh\nprintf 'SUB1_AFTER=%s|%s\n' \"${BASH_SOURCE[0]}\" \"${BASH_SOURCE[1]}\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mainBody := "printf 'MAIN_BEFORE=%s\n' \"${BASH_SOURCE[0]}\"\nsource ./sub1.sh\nprintf 'MAIN_AFTER=%s\n' \"${BASH_SOURCE[0]}\"\nlib_fn\n"
		if err := os.WriteFile(mainSh, []byte(mainBody), 0o644); err != nil {
			t.Fatal(err)
		}
		opts := baseOpts
		opts.ScriptName = "./main.sh"
		opts.ScriptFile = mainSh
		res := eng.Run(ctx, mainBody, opts)
		if res.ExitCode != 0 {
			t.Fatalf("BASH_SOURCE test failed: exit=%d stdout=%q stderr=%q", res.ExitCode, res.Stdout, res.Stderr)
		}
		for _, want := range []string{
			"MAIN_BEFORE=./main.sh\n",
			"SUB1_BEFORE=./sub1.sh|./main.sh\n",
			"SUB2=./sub2.sh|./sub1.sh|./main.sh\n",
			"SUB1_AFTER=./sub1.sh|./main.sh\n",
			"MAIN_AFTER=./main.sh\n",
			"FN=./sub2.sh|./main.sh\n",
		} {
			if !strings.Contains(res.Stdout, want) {
				t.Errorf("missing %q in BASH_SOURCE output:\n%s", want, res.Stdout)
			}
		}
	})

	t.Run("fd>=3 redirections: exec, read -u, block scope, swap 3>&1 1>&2 2>&3, dup2, and {fd}", func(t *testing.T) {
		cmd := strings.Join([]string{
			// 1. exec 3>file + write + dup 4>&3 + close 3 + write 4 + close 4
			`exec 3>fd_out.txt`,
			`echo "line1" >&3`,
			`exec 4>&3`,
			`exec 3>&-`,
			`echo "line2" >&4`,
			`exec 4>&-`,
			`exec 3<fd_out.txt`,
			`read -u 3 a; read -u 3 b`,
			`exec 3<&-`,
			`printf 'FD_RW=%s,%s\n' "$a" "$b"`,
			// 2. Block-scoped fd 3 and herestring on fd 5
			`{ echo "blk1" >&3; echo "blk2" >&3; } 3>blk.txt`,
			`printf 'BLK=%s\n' "$(tr '\n' ',' < blk.txt)"`,
			`read -u 5 hs 5<<<'herestr-ok'`,
			`printf 'HS=%s\n' "$hs"`,
			// 3. Classic stdout/stderr swap via fd 3 (verifies BOTH streams swapped)
			`{ swapped=$({ echo "to_out"; echo "to_err" >&2; } 3>&1 1>&2 2>&3); } 2>swap_err.txt`,
			`printf 'SWAP=%s|ERR=%s\n' "$swapped" "$(cat swap_err.txt)"`,
			// 4. Bash 4.1+ automatic {myfd}>file allocation
			`exec {myfd}>auto.txt`,
			`echo "auto-ok" >&$myfd`,
			`exec {myfd}>&-`,
			`printf 'AUTO=%s|fd=%s\n' "$(cat auto.txt)" "$myfd"`,
		}, "\n")
		res := eng.Run(ctx, cmd, baseOpts)
		if res.ExitCode != 0 {
			t.Fatalf("fd>=3 test failed: exit=%d stdout=%q stderr=%q err=%q", res.ExitCode, res.Stdout, res.Stderr, res.Error)
		}
		for _, want := range []string{
			"FD_RW=line1,line2\n",
			"BLK=blk1,blk2,\n",
			"HS=herestr-ok\n",
			"SWAP=to_err|ERR=to_out\n",
			"AUTO=auto-ok|fd=10\n",
		} {
			if !strings.Contains(res.Stdout, want) {
				t.Errorf("missing %q in fd>=3 output:\n%s", want, res.Stdout)
			}
		}
	})

	t.Run("$! returns strictly numeric PID for both external and subshell background jobs", func(t *testing.T) {
		cmd := strings.Join([]string{
			`(echo bg_sub >/dev/null) & p1=$!; wait "$p1"`,
			`sleep 0.2 & p2=$!; [[ "$p1" =~ ^[0-9]+$ ]] && [[ "$p2" =~ ^[0-9]+$ ]] && echo "NUMERIC_OK"`,
			`kill "$p2" 2>/dev/null || true; wait "$p2" 2>/dev/null || true`,
			`printf 'P1=%s P2=%s\n' "$p1" "$p2"`,
		}, "\n")
		res := eng.Run(ctx, cmd, baseOpts)
		if res.ExitCode != 0 {
			t.Fatalf("$! numeric PID test failed: exit=%d stdout=%q stderr=%q err=%q", res.ExitCode, res.Stdout, res.Stderr, res.Error)
		}
		if !strings.Contains(res.Stdout, "NUMERIC_OK\n") {
			t.Fatalf("expected NUMERIC_OK for $! PIDs, got:\n%s", res.Stdout)
		}
		if strings.Contains(res.Stdout, "P1=g") || strings.Contains(res.Stdout, "P2=g") {
			t.Fatalf("$! must never return token like g1: %s", res.Stdout)
		}
	})

	t.Run("fd>=3 and PIPESTATUS edge cases", func(t *testing.T) {
		cmd := strings.Join([]string{
			// 1. exec 1>&3; exec 3>&- must keep stdout (fd 1) open and writable
			`exec 3>dup_std1.txt`,
			`(exec 1>&3; exec 3>&-; echo "std1-survived")`,
			`exec 3>&-`,
			`printf 'DUP1=%s\n' "$(cat dup_std1.txt)"`,
			// 2. exec &>both.txt; exec 1>&- must keep stderr (fd 2) open
			`(exec &>dup_both.txt; echo "out1"; exec 1>&-; echo "err2" >&2; exec 2>&-)`,
			`printf 'BOTH=%s\n' "$(tr '\n' ',' < dup_both.txt)"`,
			// 3. Inner exec inside outer redirected block must NOT be wiped by block restore
			`{ exec 3>blk_inner.txt; } >/dev/null`,
			`echo "blk-kept" >&3`,
			`exec 3>&-`,
			`printf 'BLKINNER=%s\n' "$(cat blk_inner.txt)"`,
			// 4. Self-dup exec 3>&3 must not leak refcount or lock file on Windows
			`exec 3>selfdup.txt; echo "ok" >&3; exec 3>&3; exec 3>&-`,
			`printf 'SELFDUP=%s\n' "$(cat selfdup.txt)"`,
			`rm -f selfdup.txt`,
			// 5. Read-write <> shares underlying *os.File offset without pipe corruption
			`printf 'alpha\nbeta\n' > rw.txt`,
			`exec 3<>rw.txt`,
			`read -u 3 rw1`,
			`read -u 3 rw2`,
			`exec 3>&-`,
			`printf 'RW=%s,%s\n' "$rw1" "$rw2"`,
			// 6. Subshell closing fd 3 must NOT close parent fd 3
			`exec 3>sub_fd.txt`,
			`echo "p1" >&3`,
			`(exec 3>&-)`,
			`echo "p2" >&3`,
			`exec 3>&-`,
			`printf 'SUBFD=%s\n' "$(tr '\n' ',' < sub_fd.txt)"`,
			// 7. Single word evaluation on {fd}>&$((++i))
			`i=0; {myv}>&$((++i)) printf 'SINGLE=%s\n' "$i"`,
			// 8. Invalid fd / readonly auto-fd errors fail cleanly
			`(echo bad >&9) 2>/dev/null; printf 'BADFD=%d\n' "$?"`,
			`(read -u 9 x) 2>/dev/null; printf 'BADREAD=%d\n' "$?"`,
			`(readonly rofd=1; exec {rofd}>ro.txt) 2>/dev/null; printf 'ROFD=%d\n' "$?"`,
			// 9. Compound commands & traps preserve inner PIPESTATUS
			`{ false | true; }; printf 'CMP_BLK=%s\n' "${PIPESTATUS[*]}"`,
			`if false | true; then printf 'CMP_IF=%s\n' "${PIPESTATUS[*]}"; fi`,
			`(trap 'true' ERR; false | true; printf 'CMP_TRAP=%s\n' "${PIPESTATUS[*]}")`,
		}, "\n")
		res := eng.Run(ctx, cmd, baseOpts)
		if res.ExitCode != 0 {
			t.Fatalf("fd>=3/PIPESTATUS edge cases failed: exit=%d stdout=%q stderr=%q err=%q",
				res.ExitCode, res.Stdout, res.Stderr, res.Error)
		}
		for _, want := range []string{
			"DUP1=std1-survived\n",
			"BOTH=out1,err2,\n",
			"BLKINNER=blk-kept\n",
			"SELFDUP=ok\n",
			"RW=alpha,beta\n",
			"SUBFD=p1,p2,\n",
			"SINGLE=1\n",
			"BADFD=1\n",
			"BADREAD=1\n",
			"ROFD=1\n",
			"CMP_BLK=1 0\n",
			"CMP_IF=1 0\n",
			"CMP_TRAP=1 0\n",
		} {
			if !strings.Contains(res.Stdout, want) {
				t.Errorf("missing %q in output:\n%s", want, res.Stdout)
			}
		}
	})
}

func TestHelperPrintWin32PID(t *testing.T) {
	if os.Getenv("GOFASTSH_TEST_HELPER_PID") != "1" {
		return
	}
	fmt.Printf("%d\n", os.Getpid())
	time.Sleep(150 * time.Millisecond)
	os.Exit(0)
}

func TestRealExternalWin32PIDInDollarBang(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	runner := winproc.NewRunner()
	defer runner.Close()
	eng := NewEngine(runner, nil, nil, nil)
	defer eng.Close()

	dir := t.TempDir()
	posixExe := fence.ToPOSIXPath(exe)

	cmd := fmt.Sprintf(`"%s" -test.run=^TestHelperPrintWin32PID$ & bg=$!; wait "$bg"; printf 'BG_PID=%%s\n' "$bg"`, posixExe)
	res := eng.Run(context.Background(), cmd, types.RunOptions{
		Cwd:     dir,
		Timeout: 10 * time.Second,
		Env:     map[string]string{"GOFASTSH_TEST_HELPER_PID": "1"},
	})
	if res.ExitCode != 0 {
		t.Fatalf("real PID test failed: exit=%d stdout=%q stderr=%q err=%q", res.ExitCode, res.Stdout, res.Stderr, res.Error)
	}
	lines := strings.Split(strings.TrimSpace(res.Stdout), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected 2 lines (child Win32 PID and BG_PID=...), got %q", res.Stdout)
	}
	childPID, err1 := strconv.Atoi(strings.TrimSpace(lines[0]))
	bgStr := strings.TrimPrefix(strings.TrimSpace(lines[len(lines)-1]), "BG_PID=")
	bgPID, err2 := strconv.Atoi(bgStr)
	if err1 != nil || err2 != nil || childPID <= 0 || bgPID != childPID {
		t.Fatalf("expected $! (%d) == real external Win32 PID (%d), raw stdout=%q", bgPID, childPID, res.Stdout)
	}
}

func TestPooledRunnerIsolationDynamicBgAndConcurrency(t *testing.T) {
	runner := winproc.NewRunner()
	defer runner.Close()
	eng := NewEngine(runner, nil, nil, nil)
	defer eng.Close()

	dir := t.TempDir()
	ctx := context.Background()
	opts := types.RunOptions{Cwd: dir, Timeout: 10 * time.Second}

	// 1. Dirty run mutates functions, aliases, traps, opts, readonly, extra FDs, exported vars, TMPDIR, cd.
	dirty := strings.Join([]string{
		`dirty_fn() { echo LEAKED_FN; }`,
		`alias dirty_al='echo LEAKED_AL'`,
		`export LEAK_VAR=bad`,
		`export TMPDIR=/nonexistent_tmp`,
		`readonly RO_LEAK=1`,
		`set -e`,
		`trap 'echo LEAKED_TRAP' EXIT`,
		`exec 3>pool_leak.txt`,
		`echo x >&3`,
		`cd /tmp`,
		`true | false || true`,
	}, "\n")
	_ = eng.Run(ctx, dirty, opts)

	// 2. Next run on pooled Runner must see pristine Bash state: OLDPWD unset, zero leaks, uid=999 rejected as ReadOnly.
	clean := strings.Join([]string{
		`printf 'OLDPWD=%s\n' "${OLDPWD-UNSET}"`,
		`printf 'LEAK_VAR=%s\n' "${LEAK_VAR-UNSET}"`,
		`type dirty_fn >/dev/null 2>&1; printf 'HAS_FN=%d\n' "$?"`,
		`(echo x >&3) 2>/dev/null; printf 'HAS_FD3=%d\n' "$?"`,
		`printf 'PIPE=%s\n' "${PIPESTATUS[*]}"`,
		`(uid=999) 2>/dev/null; printf 'UID_RO=%d\n' "$?"`,
	}, "\n")
	res := eng.Run(ctx, clean, opts)
	if res.ExitCode != 0 {
		t.Fatalf("clean pooled run failed: exit=%d stdout=%q stderr=%q err=%q", res.ExitCode, res.Stdout, res.Stderr, res.Error)
	}
	for _, want := range []string{
		"OLDPWD=UNSET\n",
		"LEAK_VAR=UNSET\n",
		"HAS_FN=1\n",
		"HAS_FD3=1\n",
		"UID_RO=1\n",
	} {
		if !strings.Contains(res.Stdout, want) {
			t.Errorf("pooled state check missing %q in:\n%s", want, res.Stdout)
		}
	}

	// 3. Verify unset of opts.Env variable is respected by external children.
	unsetRes := eng.Run(ctx, `unset CUSTOM_PASS; printenv CUSTOM_PASS || echo UNSET_OK`, types.RunOptions{
		Cwd:     dir,
		Timeout: 5 * time.Second,
		Env:     map[string]string{"CUSTOM_PASS": "secret"},
		NoBuiltin: map[string]bool{"printenv": true},
	})
	if unsetRes.ExitCode != 0 || strings.TrimSpace(unsetRes.Stdout) != "UNSET_OK" {
		t.Fatalf("expected unset opts.Env var to disappear in external child, got exit=%d stdout=%q stderr=%q",
			unsetRes.ExitCode, unsetRes.Stdout, unsetRes.Stderr)
	}

	// 4. Dynamic background via eval '&' must not corrupt pooled Runner.
	bgRes := eng.Run(ctx, `eval '(sleep 0.05; echo BG) &'`, opts)
	if bgRes.ExitCode != 0 {
		t.Fatalf("eval background failed: exit=%d stderr=%q", bgRes.ExitCode, bgRes.Stderr)
	}
	for i := 0; i < 20; i++ {
		r := eng.Run(ctx, `echo ok`, opts)
		if r.ExitCode != 0 || r.Stdout != "ok\n" {
			t.Fatalf("post-eval-bg run %d failed: %+v", i, r)
		}
	}

	// 5. 16-goroutine concurrent stress on shared Engine (AST cache, runnerPool, fd>=3, env overlays, InvalidateAll).
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				var c string
				if i%3 == 0 {
					c = `true | false; printf '%s' "${PIPESTATUS[*]}"`
				} else if i%3 == 1 {
					c = `read -u 4 v 4<<<'conc'; printf '%s' "$v"`
				} else {
					c = `printf '%s' "$CONC_ID"`
				}
				r := eng.Run(ctx, c, types.RunOptions{
					Cwd:     dir,
					Timeout: 5 * time.Second,
					Env:     map[string]string{"CONC_ID": fmt.Sprintf("g%d", id)},
				})
				if r.ExitCode != 0 {
					errs <- fmt.Errorf("g%d iter%d exit=%d stderr=%q err=%q", id, i, r.ExitCode, r.Stderr, r.Error)
					return
				}
				want := "0 1"
				if i%3 == 1 {
					want = "conc"
				} else if i%3 == 2 {
					want = fmt.Sprintf("g%d", id)
				}
				if r.Stdout != want {
					errs <- fmt.Errorf("g%d iter%d stdout=%q want=%q", id, i, r.Stdout, want)
					return
				}
				if id == 0 && i == 7 {
					eng.InvalidateAll()
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}
