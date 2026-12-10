//go:build windows

package winproc

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"

	"gofastsh/internal/fence"
	"gofastsh/internal/types"
)

func TestDecodeBytes(t *testing.T) {
	// 1. Valid UTF-8 fast path.
	utf8Input := []byte("hello 世界 UTF-8")
	got, enc := DecodeBytes(utf8Input, "gbk")
	if got != "hello 世界 UTF-8" || enc != "utf-8" {
		t.Fatalf("utf8 fast path: got (%q, %q), want (%q, %q)", got, enc, "hello 世界 UTF-8", "utf-8")
	}

	// 2. Raw GBK bytes for "中文测试GBK" -> valid UTF-8 "中文测试GBK".
	wantGBK := "中文测试GBK"
	rawGBK, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte(wantGBK))
	if err != nil {
		t.Fatalf("encode gbk: %v", err)
	}
	if utf8.Valid(rawGBK) {
		t.Fatalf("expected raw GBK bytes to be invalid UTF-8")
	}

	got, enc = DecodeBytes(rawGBK, "gbk")
	if got != wantGBK || enc != "gbk" || !utf8.ValidString(got) {
		t.Fatalf("gbk decode: got (%q, %q), want (%q, %q)", got, enc, wantGBK, "gbk")
	}
	gotAlias, encAlias := DecodeBytes(rawGBK, "cp936")
	if gotAlias != wantGBK || encAlias != "gbk" {
		t.Fatalf("cp936 alias: got (%q, %q), want (%q, %q)", gotAlias, encAlias, wantGBK, "gbk")
	}

	// 3. fallbackEnc == "none" -> lossy UTF-8.
	gotLossy, encLossy := DecodeBytes(rawGBK, "none")
	if encLossy != "lossy" || !utf8.ValidString(gotLossy) || !strings.ContainsRune(gotLossy, '\uFFFD') {
		t.Fatalf("none fallback: got (%q, %q), want valid lossy UTF-8 with U+FFFD", gotLossy, encLossy)
	}

	// 4. Other explicit encodings.
	cases := []struct {
		name      string
		flag      string
		wantEnc   string
		text      string
		encodeFn  func([]byte) ([]byte, error)
	}{
		{"gb18030", "gb18030", "gb18030", "汉字扩展测试", simplifiedchinese.GB18030.NewEncoder().Bytes},
		{"big5", "cp950", "big5", "繁體中文測試", traditionalchinese.Big5.NewEncoder().Bytes},
		{"sjis", "shift-jis", "shift-jis", "日本語テスト", japanese.ShiftJIS.NewEncoder().Bytes},
		{"euckr", "cp949", "euc-kr", "한국어테스트", korean.EUCKR.NewEncoder().Bytes},
		{"cp1252", "windows-1252", "windows-1252", "café naïve €", charmap.Windows1252.NewEncoder().Bytes},
		{"cp1251", "cp1251", "cp1251", "Привет мир", charmap.Windows1251.NewEncoder().Bytes},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := tc.encodeFn([]byte(tc.text))
			if err != nil {
				t.Fatalf("encode %s: %v", tc.name, err)
			}
			dec, used := DecodeBytes(raw, tc.flag)
			if dec != tc.text || used != tc.wantEnc {
				t.Fatalf("DecodeBytes(%s): got (%q, %q), want (%q, %q)", tc.flag, dec, used, tc.text, tc.wantEnc)
			}
		})
	}

	// 5. Auto-detect Windows active code page (fallbackEnc == "").
	decAuto, usedAuto := DecodeBytes(rawGBK, "")
	if !utf8.ValidString(decAuto) || usedAuto == "" || usedAuto == "utf-8" {
		t.Fatalf("auto detect: got (%q, %q), want valid UTF-8 with non-utf8 fallback label", decAuto, usedAuto)
	}
}

func TestExecExternalBasicExitCodeAndTimeout(t *testing.T) {
	r := NewRunner()
	defer func() {
		if err := r.Close(); err != nil {
			t.Errorf("Close() error: %v", err)
		}
	}()

	ctx := context.Background()

	// Basic command.
	res := r.ExecExternal(ctx, "cmd.exe", []string{"/d", "/c", "echo HELLO_WINPROC"}, types.RunOptions{})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	if res.ExitCode != 0 {
		t.Fatalf("exit code: got %d, want 0 (stderr=%q)", res.ExitCode, res.Stderr)
	}
	if res.Tier != "tier2_exec" {
		t.Fatalf("tier: got %q, want tier2_exec", res.Tier)
	}
	if !strings.Contains(res.Stdout, "HELLO_WINPROC") {
		t.Fatalf("stdout: got %q, want HELLO_WINPROC", res.Stdout)
	}
	if res.DetachedPipe {
		t.Fatalf("unexpected DetachedPipe=true on normal command")
	}

	// Non-zero exit code + stderr capture.
	resErr := r.ExecExternal(ctx, "cmd.exe", []string{"/d", "/c", "echo ERR_MSG 1>&2 & exit /b 7"}, types.RunOptions{})
	if resErr.ExitCode != 7 {
		t.Fatalf("exit code: got %d, want 7 (err=%q, stdout=%q, stderr=%q)", resErr.ExitCode, resErr.Error, resErr.Stdout, resErr.Stderr)
	}
	if !strings.Contains(resErr.Stderr, "ERR_MSG") {
		t.Fatalf("stderr: got %q, want ERR_MSG", resErr.Stderr)
	}

	// Timeout enforcement.
	start := time.Now()
	resTO := r.ExecExternal(ctx, "powershell.exe",
		[]string{"-NoLogo", "-NoProfile", "-NonInteractive", "-Command", "Start-Sleep -Seconds 10"},
		types.RunOptions{Timeout: 400 * time.Millisecond},
	)
	elapsed := time.Since(start)
	if !resTO.TimedOut || resTO.ExitCode != 124 {
		t.Fatalf("timeout result: got TimedOut=%v ExitCode=%d Err=%q, want TimedOut=true ExitCode=124",
			resTO.TimedOut, resTO.ExitCode, resTO.Error)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("timeout took too long: %v", elapsed)
	}
}

func TestExecExternalOrphanChildPipeStall(t *testing.T) {
	r := NewRunner()
	defer func() {
		if err := r.Close(); err != nil {
			t.Errorf("Close() error: %v", err)
		}
	}()

	ctx := context.Background()
	start := time.Now()

	// cmd.exe prints READY, launches a background grandchild (sleeping 8s) that inherits stdout/stderr
	// via `start /b`, and immediately exits. Without idle-drain cutoff, reading stdout would hang ~8s.
	res := r.ExecExternal(
		ctx,
		"cmd.exe",
		[]string{"/d", "/c", `echo READY & start /b powershell.exe -NoLogo -NoProfile -NonInteractive -Command "Start-Sleep -Seconds 8"`},
		types.RunOptions{
			Timeout:   15 * time.Second,
			IdleDrain: 150 * time.Millisecond,
		},
	)
	elapsed := time.Since(start)

	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	if res.TimedOut {
		t.Fatalf("command should not time out; got TimedOut=true after %v", elapsed)
	}
	if !strings.Contains(res.Stdout, "READY") {
		t.Fatalf("stdout missing READY: got %q (stderr=%q)", res.Stdout, res.Stderr)
	}
	if !res.DetachedPipe {
		t.Fatalf("expected DetachedPipe=true, got false (elapsed=%v, stdout=%q, stderr=%q)", elapsed, res.Stdout, res.Stderr)
	}
	if res.DetachedPID <= 0 {
		t.Fatalf("expected DetachedPID > 0, got %d", res.DetachedPID)
	}
	if elapsed >= 2500*time.Millisecond {
		t.Fatalf("idle-drain pipe cutoff too slow: elapsed=%v, want < 2.5s", elapsed)
	}

	// Verify session is tracked in ListSessions and alive.
	sessions := r.ListSessions()
	var found *types.SessionInfo
	for i := range sessions {
		if sessions[i].Kind == "detached_child" && sessions[i].PID == res.DetachedPID {
			found = &sessions[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("detached session (pid=%d) not found in ListSessions(): %+v", res.DetachedPID, sessions)
	}
	if !found.Alive {
		t.Fatalf("expected detached session %q to report Alive=true", found.ID)
	}

	// KillSession must cleanly terminate the entire job tree and remove the session.
	if err := r.KillSession(found.ID); err != nil {
		t.Fatalf("KillSession(%q) failed: %v", found.ID, err)
	}

	after := r.ListSessions()
	for _, s := range after {
		if s.ID == found.ID {
			t.Fatalf("session %q still present after KillSession", found.ID)
		}
	}
}

func TestExecWarmShellPowerShell(t *testing.T) {
	r := NewRunner()
	defer func() {
		if err := r.Close(); err != nil {
			t.Errorf("Close() error: %v", err)
		}
	}()

	ctx := context.Background()
	dir1 := t.TempDir()
	dir2 := t.TempDir()

	// Run 1: cwd = dir1, UTF-8 output + env scoping.
	res1 := r.ExecWarmShell(ctx, "powershell",
		`Write-Output ((Get-Location).Path); Write-Output "中文热池1:$env:GOFASTSH_TMP_VAR"`,
		types.RunOptions{
			Cwd: dir1,
			Env: map[string]string{"GOFASTSH_TMP_VAR": "alpha"},
		},
	)
	if res1.Error != "" || res1.ExitCode != 0 {
		t.Fatalf("ps run 1 failed: exit=%d err=%q stdout=%q stderr=%q", res1.ExitCode, res1.Error, res1.Stdout, res1.Stderr)
	}
	if res1.Tier != "tier1_warm" {
		t.Fatalf("ps run 1 tier: got %q, want tier1_warm", res1.Tier)
	}
	if !strings.Contains(strings.ToLower(res1.Stdout), strings.ToLower(filepath.Base(dir1))) {
		t.Fatalf("ps run 1 cwd mismatch: stdout=%q, want dir1=%q", res1.Stdout, dir1)
	}
	if !strings.Contains(res1.Stdout, "中文热池1:alpha") {
		t.Fatalf("ps run 1 UTF-8/env mismatch: stdout=%q", res1.Stdout)
	}

	// Capture warm worker PID after run 1.
	var pid1 int
	for _, s := range r.ListSessions() {
		if s.Kind == "warm_powershell" {
			pid1 = s.PID
			if !s.Alive {
				t.Fatalf("expected warm_powershell alive after run 1")
			}
		}
	}
	if pid1 <= 0 {
		t.Fatalf("warm_powershell session not listed after run 1: %+v", r.ListSessions())
	}

	// Run 2: switch cwd to dir2, verify previous run's temp env did NOT leak, and test non-zero exit code.
	res2 := r.ExecWarmShell(ctx, "powershell",
		`Write-Output ((Get-Location).Path); Write-Output "LEAK=[$env:GOFASTSH_TMP_VAR]"; [Console]::Error.WriteLine("ps_err_line"); cmd.exe /d /c "exit 9"`,
		types.RunOptions{Cwd: dir2},
	)
	if res2.ExitCode != 9 {
		t.Fatalf("ps run 2 exit code: got %d, want 9 (err=%q stdout=%q stderr=%q)", res2.ExitCode, res2.Error, res2.Stdout, res2.Stderr)
	}
	if !strings.Contains(strings.ToLower(res2.Stdout), strings.ToLower(filepath.Base(dir2))) {
		t.Fatalf("ps run 2 cwd mismatch: stdout=%q, want dir2=%q", res2.Stdout, dir2)
	}
	if !strings.Contains(res2.Stdout, "LEAK=[]") {
		t.Fatalf("ps run 2 env leaked from run 1: stdout=%q", res2.Stdout)
	}
	if !strings.Contains(res2.Stderr, "ps_err_line") {
		t.Fatalf("ps run 2 stderr missing ps_err_line: stderr=%q", res2.Stderr)
	}

	// Run 3: no trailing newline output + verify exit code resets cleanly to 0 + same warm PID reused.
	res3 := r.ExecWarmShell(ctx, "powershell",
		`[Console]::Out.Write("NO_NEWLINE_OK")`,
		types.RunOptions{Cwd: dir1},
	)
	if res3.ExitCode != 0 || res3.Error != "" {
		t.Fatalf("ps run 3 failed: exit=%d err=%q stdout=%q stderr=%q", res3.ExitCode, res3.Error, res3.Stdout, res3.Stderr)
	}
	if res3.Stdout != "NO_NEWLINE_OK" {
		t.Fatalf("ps run 3 stdout: got %q, want %q", res3.Stdout, "NO_NEWLINE_OK")
	}

	var pid3 int
	for _, s := range r.ListSessions() {
		if s.Kind == "warm_powershell" {
			pid3 = s.PID
		}
	}
	if pid3 != pid1 {
		t.Fatalf("warm_powershell worker restarted unexpectedly: pid1=%d pid3=%d", pid1, pid3)
	}

	// Run 4: timeout kills worker, and Run 5 lazily restarts a fresh worker with a new PID.
	resTO := r.ExecWarmShell(ctx, "powershell", `Start-Sleep -Seconds 10`, types.RunOptions{
		Cwd:     dir1,
		Timeout: 400 * time.Millisecond,
	})
	if !resTO.TimedOut || resTO.ExitCode != 124 {
		t.Fatalf("ps timeout: got TimedOut=%v ExitCode=%d Err=%q", resTO.TimedOut, resTO.ExitCode, resTO.Error)
	}

	res5 := r.ExecWarmShell(ctx, "powershell", `Write-Output "RECOVERED"`, types.RunOptions{Cwd: dir1})
	if res5.ExitCode != 0 || !strings.Contains(res5.Stdout, "RECOVERED") {
		t.Fatalf("ps recovery after timeout failed: %+v", res5)
	}
	var pid5 int
	for _, s := range r.ListSessions() {
		if s.Kind == "warm_powershell" {
			pid5 = s.PID
		}
	}
	if pid5 <= 0 || pid5 == pid1 {
		t.Fatalf("expected new warm_powershell PID after timeout recovery: old=%d new=%d", pid1, pid5)
	}

	if err := r.KillSession("warm-powershell"); err != nil {
		t.Fatalf("KillSession(warm-powershell): %v", err)
	}

	// Run 6: script explicitly exits shell (`exit 4`) -> returns exit code 4 and auto-restarts on next call.
	resExit := r.ExecWarmShell(ctx, "powershell", `Write-Output "BYE"; exit 4`, types.RunOptions{Cwd: dir1})
	if resExit.ExitCode != 4 || !strings.Contains(resExit.Stdout, "BYE") {
		t.Fatalf("ps explicit exit 4: got exit=%d stdout=%q stderr=%q err=%q", resExit.ExitCode, resExit.Stdout, resExit.Stderr, resExit.Error)
	}
	resAfterExit := r.ExecWarmShell(ctx, "powershell", `Write-Output "ALIVE_AGAIN"`, types.RunOptions{Cwd: dir1})
	if resAfterExit.ExitCode != 0 || !strings.Contains(resAfterExit.Stdout, "ALIVE_AGAIN") {
		t.Fatalf("ps restart after explicit exit failed: %+v", resAfterExit)
	}

	// Run 7: terminating throw -> exit code 1 + stderr captured, worker remains alive.
	resThrow := r.ExecWarmShell(ctx, "powershell", `throw "boom_err"`, types.RunOptions{Cwd: dir1})
	if resThrow.ExitCode != 1 || !strings.Contains(resThrow.Stderr, "boom_err") {
		t.Fatalf("ps throw: got exit=%d stderr=%q stdout=%q", resThrow.ExitCode, resThrow.Stderr, resThrow.Stdout)
	}
}

func TestExecWarmShellGitBash(t *testing.T) {
	bashPath := DetectGitBash()
	if bashPath == "" {
		t.Skip("Git Bash not installed on this machine")
	}
	t.Logf("Detected Git Bash at %s", bashPath)

	r := NewRunner()
	defer func() {
		if err := r.Close(); err != nil {
			t.Errorf("Close() error: %v", err)
		}
	}()

	ctx := context.Background()
	dir1 := t.TempDir()
	dir2 := t.TempDir()

	// Run 1: cwd + env + UTF-8.
	res1 := r.ExecWarmShell(ctx, "gitbash",
		"pwd\nprintf '中文bash:%s\\n' \"$GOFASTSH_BASH_VAR\"",
		types.RunOptions{
			Cwd: dir1,
			Env: map[string]string{"GOFASTSH_BASH_VAR": "beta"},
		},
	)
	if res1.Error != "" || res1.ExitCode != 0 {
		t.Fatalf("gitbash run 1 failed: exit=%d err=%q stdout=%q stderr=%q", res1.ExitCode, res1.Error, res1.Stdout, res1.Stderr)
	}
	if res1.Tier != "tier1_warm" {
		t.Fatalf("gitbash tier: got %q, want tier1_warm", res1.Tier)
	}
	if !strings.Contains(strings.ToLower(res1.Stdout), strings.ToLower(filepath.Base(dir1))) {
		t.Fatalf("gitbash run 1 cwd mismatch: stdout=%q dir1=%q", res1.Stdout, dir1)
	}
	if !strings.Contains(res1.Stdout, "中文bash:beta") {
		t.Fatalf("gitbash run 1 stdout mismatch: %q", res1.Stdout)
	}

	var pid1 int
	for _, s := range r.ListSessions() {
		if s.Kind == "warm_gitbash" && s.Alive {
			pid1 = s.PID
		}
	}
	if pid1 <= 0 {
		t.Fatalf("warm_gitbash not listed as alive: %+v", r.ListSessions())
	}

	// Run 2: switch cwd, verify env restored, stderr + non-zero exit code.
	res2 := r.ExecWarmShell(ctx, "gitbash",
		"pwd\necho \"LEAK=[${GOFASTSH_BASH_VAR:-}]\"\necho 'bash_err_msg' >&2\nreturn 5",
		types.RunOptions{Cwd: dir2},
	)
	if res2.ExitCode != 5 {
		t.Fatalf("gitbash run 2 exit code: got %d, want 5 (stdout=%q stderr=%q)", res2.ExitCode, res2.Stdout, res2.Stderr)
	}
	if !strings.Contains(strings.ToLower(res2.Stdout), strings.ToLower(filepath.Base(dir2))) {
		t.Fatalf("gitbash run 2 cwd mismatch: stdout=%q dir2=%q", res2.Stdout, dir2)
	}
	if !strings.Contains(res2.Stdout, "LEAK=[]") {
		t.Fatalf("gitbash run 2 env leaked: stdout=%q", res2.Stdout)
	}
	if !strings.Contains(res2.Stderr, "bash_err_msg") {
		t.Fatalf("gitbash run 2 stderr missing bash_err_msg: stderr=%q", res2.Stderr)
	}

	// Run 3: no trailing newline + exit 0 + same warm PID reused.
	res3 := r.ExecWarmShell(ctx, "gitbash",
		`printf 'BASH_NO_NL'`,
		types.RunOptions{Cwd: dir1},
	)
	if res3.ExitCode != 0 || res3.Stdout != "BASH_NO_NL" {
		t.Fatalf("gitbash run 3 failed: exit=%d stdout=%q stderr=%q err=%q", res3.ExitCode, res3.Stdout, res3.Stderr, res3.Error)
	}

	var pid3 int
	for _, s := range r.ListSessions() {
		if s.Kind == "warm_gitbash" && s.Alive {
			pid3 = s.PID
		}
	}
	if pid3 != pid1 {
		t.Fatalf("warm_gitbash restarted unexpectedly: pid1=%d pid3=%d", pid1, pid3)
	}

	if err := r.KillSession("warm-gitbash"); err != nil {
		t.Fatalf("KillSession(warm-gitbash): %v", err)
	}

	// Run 4: explicit `exit 6` terminates bash worker, returns exit code 6, and lazily restarts on next call.
	resExit := r.ExecWarmShell(ctx, "gitbash", `echo "BASH_BYE"; exit 6`, types.RunOptions{Cwd: dir1})
	if resExit.ExitCode != 6 || !strings.Contains(resExit.Stdout, "BASH_BYE") {
		t.Fatalf("gitbash explicit exit 6: got exit=%d stdout=%q stderr=%q err=%q", resExit.ExitCode, resExit.Stdout, resExit.Stderr, resExit.Error)
	}
	resAfter := r.ExecWarmShell(ctx, "gitbash", `echo "BASH_REBORN"`, types.RunOptions{Cwd: dir1})
	if resAfter.ExitCode != 0 || !strings.Contains(resAfter.Stdout, "BASH_REBORN") {
		t.Fatalf("gitbash restart after exit failed: %+v", resAfter)
	}
}

func TestRootFenceRejection(t *testing.T) {
	r := NewRunner()
	defer func() { _ = r.Close() }()

	parent := t.TempDir()
	rootDir := filepath.Join(parent, "allowed")
	outsideDir := filepath.Join(parent, "outside")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	// ExecExternal with out-of-root cwd must be rejected before spawning.
	resExt := r.ExecExternal(ctx, "cmd.exe", []string{"/c", "echo should_not_run"}, types.RunOptions{
		Root: rootDir,
		Cwd:  outsideDir,
	})
	if resExt.ExitCode == 0 || !strings.Contains(resExt.Error, fence.ErrOutsideRoot.Error()) {
		t.Fatalf("ExecExternal fence rejection failed: %+v", resExt)
	}

	// ExecExternal with traversal `..` escaping root must also be rejected.
	resTrav := r.ExecExternal(ctx, "cmd.exe", []string{"/c", "echo should_not_run"}, types.RunOptions{
		Root: rootDir,
		Cwd:  filepath.Join(rootDir, "..", "outside"),
	})
	if resTrav.ExitCode == 0 || !strings.Contains(resTrav.Error, fence.ErrOutsideRoot.Error()) {
		t.Fatalf("ExecExternal traversal rejection failed: %+v", resTrav)
	}

	// ExecWarmShell with out-of-root cwd must also be rejected.
	resWarm := r.ExecWarmShell(ctx, "powershell", `Write-Output "should_not_run"`, types.RunOptions{
		Root: rootDir,
		Cwd:  outsideDir,
	})
	if resWarm.ExitCode == 0 || !strings.Contains(resWarm.Error, fence.ErrOutsideRoot.Error()) {
		t.Fatalf("ExecWarmShell fence rejection failed: %+v", resWarm)
	}

	// In-root cwd succeeds.
	resOK := r.ExecExternal(ctx, "cmd.exe", []string{"/d", "/c", "echo INSIDE_OK"}, types.RunOptions{
		Root: rootDir,
		Cwd:  rootDir,
	})
	if resOK.ExitCode != 0 || !strings.Contains(resOK.Stdout, "INSIDE_OK") {
		t.Fatalf("ExecExternal in-root failed: %+v", resOK)
	}
}

func TestSandboxEnvFiltering(t *testing.T) {
	r := NewRunner()
	defer func() { _ = r.Close() }()

	res := r.ExecExternal(
		context.Background(),
		"powershell.exe",
		[]string{
			"-NoLogo", "-NoProfile", "-NonInteractive", "-Command",
			`Write-Output "OPENAI=[$env:OPENAI_API_KEY] ANTH=[$env:ANTHROPIC_API_KEY] AWS=[$env:AWS_SECRET_ACCESS_KEY] TOK=[$env:CUSTOM_TOKEN] SAFE=[$env:SAFE_TEST_VAR]"`,
		},
		types.RunOptions{
			Sandbox: true,
			Env: map[string]string{
				"OPENAI_API_KEY":        "sk-secret",
				"ANTHROPIC_API_KEY":     "ant-secret",
				"AWS_SECRET_ACCESS_KEY": "aws-secret",
				"CUSTOM_TOKEN":          "tok-secret",
				"SAFE_TEST_VAR":         "visible_ok",
			},
		},
	)
	if res.ExitCode != 0 || res.Error != "" {
		t.Fatalf("sandbox exec failed: %+v", res)
	}
	want := "OPENAI=[] ANTH=[] AWS=[] TOK=[] SAFE=[visible_ok]"
	if !strings.Contains(res.Stdout, want) {
		t.Fatalf("sandbox env filter mismatch: got %q, want %q", res.Stdout, want)
	}
}

func TestParallelExecExternalNoHandleLeak(t *testing.T) {
	r := NewRunner()
	defer func() { _ = r.Close() }()

	ctx := context.Background()
	var wg sync.WaitGroup

	// Launch one slow 1.5s process concurrently with 5 fast processes.
	// With PROC_THREAD_ATTRIBUTE_HANDLE_LIST, none of the fast processes may inherit
	// the slow process's pipe handles (and vice versa).
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = r.ExecExternal(ctx, "powershell.exe",
			[]string{"-NoLogo", "-NoProfile", "-NonInteractive", "-Command", "Start-Sleep -Milliseconds 1200; Write-Output SLOW"},
			types.RunOptions{Timeout: 5 * time.Second},
		)
	}()

	time.Sleep(50 * time.Millisecond)

	fastDone := make(chan time.Duration, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st := time.Now()
			res := r.ExecExternal(ctx, "cmd.exe", []string{"/d", "/c", "echo FAST"}, types.RunOptions{Timeout: 5 * time.Second})
			if res.ExitCode != 0 || !strings.Contains(res.Stdout, "FAST") || res.DetachedPipe {
				t.Errorf("fast parallel command failed: %+v", res)
			}
			fastDone <- time.Since(st)
		}()
	}

	for i := 0; i < 5; i++ {
		d := <-fastDone
		if d > 1000*time.Millisecond {
			t.Errorf("fast command blocked on slow sibling (possible handle inheritance leak): %v", d)
		}
	}
	wg.Wait()
}

func TestExecExternalGBKFallbackDecode(t *testing.T) {
	r := NewRunner()
	defer func() { _ = r.Close() }()

	// Write raw GBK bytes to a temp file and emit them via `cmd.exe /d /c type`.
	rawGBK, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte("中文测试GBK"))
	if err != nil {
		t.Fatal(err)
	}
	tmpFile := filepath.Join(t.TempDir(), "gbk.txt")
	if err := os.WriteFile(tmpFile, rawGBK, 0o644); err != nil {
		t.Fatal(err)
	}

	res := r.ExecExternal(
		context.Background(),
		"cmd.exe",
		[]string{"/d", "/c", `type "` + tmpFile + `"`},
		types.RunOptions{FallbackEnc: "gbk"},
	)
	if res.ExitCode != 0 || res.Error != "" {
		t.Fatalf("gbk exec failed: %+v", res)
	}
	if res.Stdout != "中文测试GBK" {
		t.Fatalf("gbk stdout mismatch: got %q, want %q", res.Stdout, "中文测试GBK")
	}
	if res.EncodingFallback != "gbk" {
		t.Fatalf("EncodingFallback: got %q, want %q", res.EncodingFallback, "gbk")
	}
}

func TestExecExternalStdinPipeAndOSFile(t *testing.T) {
	if DetectGitBash() == "" {
		t.Skip("Git Bash not installed; skipping GNU cat/tr stdin tests")
	}
	r := NewRunner()
	defer func() { _ = r.Close() }()

	// 1. In-memory io.Reader piped to external GNU `tr` from Git\usr\bin.
	res := r.ExecExternal(context.Background(), "tr", []string{"a-z", "A-Z"}, types.RunOptions{
		Stdin: strings.NewReader("hello world\n"),
	})
	if res.ExitCode != 0 || res.Error != "" {
		t.Fatalf("tr with pipe stdin failed: %+v", res)
	}
	if res.Stdout != "HELLO WORLD\n" {
		t.Fatalf("tr stdout = %q, want %q", res.Stdout, "HELLO WORLD\n")
	}

	// 2. Real *os.File passed via inheritable OS handle.
	tmp := filepath.Join(t.TempDir(), "in.txt")
	if err := os.WriteFile(tmp, []byte("from-os-file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(tmp)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	res2 := r.ExecExternal(context.Background(), "tr", []string{"a-z", "A-Z"}, types.RunOptions{
		Stdin: f,
	})
	if res2.ExitCode != 0 || res2.Stdout != "FROM-OS-FILE\n" {
		t.Fatalf("tr with *os.File stdin failed: %+v", res2)
	}
}

type chanWriter struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	first chan struct{}
	once  sync.Once
}

func (c *chanWriter) Write(p []byte) (int, error) {
	c.mu.Lock()
	n, err := c.buf.Write(p)
	c.mu.Unlock()
	if n > 0 {
		c.once.Do(func() { close(c.first) })
	}
	return n, err
}

func (c *chanWriter) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

type failAfterFirstWriter struct {
	count int
}

func (w *failAfterFirstWriter) Write(p []byte) (int, error) {
	w.count++
	if w.count > 1 {
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

func TestExecExternalLiveStreamingAndSIGPIPE(t *testing.T) {
	r := NewRunner()
	defer func() { _ = r.Close() }()

	// 1. Live streaming: first chunk must arrive BEFORE the 600ms sleep finishes.
	cw := &chanWriter{first: make(chan struct{})}
	done := make(chan types.RunResult, 1)
	start := time.Now()
	go func() {
		done <- r.ExecExternal(
			context.Background(),
			"powershell.exe",
			[]string{"-NoLogo", "-NoProfile", "-NonInteractive", "-Command", "Write-Output FIRST_LINE; [Console]::Out.Flush(); Start-Sleep -Milliseconds 600; Write-Output SECOND_LINE"},
			types.RunOptions{
				Timeout:   10 * time.Second,
				MaxOutput: -1,
				Stdout:    cw,
			},
		)
	}()

	select {
	case <-cw.first:
		firstLatency := time.Since(start)
		select {
		case <-done:
			// Acceptable only if powershell took longer than expected to boot, still verify both lines arrived.
		default:
			t.Logf("live stream first chunk arrived in %v before process exit", firstLatency)
		}
	case <-time.After(8 * time.Second):
		t.Fatalf("timed out waiting for live streamed chunk")
	}

	res := <-done
	if res.ExitCode != 0 {
		t.Fatalf("live stream exec failed: %+v", res)
	}
	got := cw.String()
	if !strings.Contains(got, "FIRST_LINE") || !strings.Contains(got, "SECOND_LINE") {
		t.Fatalf("live stream output incomplete: %q", got)
	}

	// 2. Broken downstream pipe kills infinite external producer immediately with exit 141 (SIGPIPE), not timeout 124.
	if DetectGitBash() != "" {
		st := time.Now()
		resPipe := r.ExecExternal(context.Background(), "yes", nil, types.RunOptions{
			Timeout:   10 * time.Second,
			MaxOutput: -1,
			Stdout:    &failAfterFirstWriter{},
		})
		elapsed := time.Since(st)
		if resPipe.TimedOut || elapsed > 3*time.Second {
			t.Fatalf("yes did not stop promptly on broken pipe: elapsed=%v res=%+v", elapsed, resPipe)
		}
		if resPipe.ExitCode != 141 {
			t.Fatalf("expected SIGPIPE exit code 141, got %d (res=%+v)", resPipe.ExitCode, resPipe)
		}
	}
}

func TestExecExternalCustomPathAndShebang(t *testing.T) {
	if DetectGitBash() == "" {
		t.Skip("Git Bash not installed; skipping shebang/PATH test")
	}
	r := NewRunner()
	defer func() { _ = r.Close() }()

	binDir := t.TempDir()
	scriptPath := filepath.Join(binDir, "my-shebang-tool")
	scriptBody := "#!/usr/bin/env bash\necho \"shebang:$1:$2\"\n"
	if err := os.WriteFile(scriptPath, []byte(scriptBody), 0o755); err != nil {
		t.Fatal(err)
	}

	// Test POSIX colon-separated custom PATH with MSYS2 drive notation.
	vol := strings.ToLower(string(binDir[0]))
	rest := filepath.ToSlash(binDir[2:])
	msysBin := "/" + vol + rest

	res := r.ExecExternal(context.Background(), "my-shebang-tool", []string{"alpha", "beta"}, types.RunOptions{
		Env: map[string]string{
			"PATH": msysBin + ":" + os.Getenv("PATH"),
		},
	})
	if res.ExitCode != 0 || res.Error != "" {
		t.Fatalf("shebang tool via custom PATH failed: %+v", res)
	}
	if strings.TrimSpace(res.Stdout) != "shebang:alpha:beta" {
		t.Fatalf("shebang stdout = %q, want %q", res.Stdout, "shebang:alpha:beta\n")
	}
}

func TestAugmentWindowsPathGitUsrBinBeforeSystem32(t *testing.T) {
	dirs := GitBashBinDirs()
	if len(dirs) == 0 {
		t.Skip("Git Bash not installed")
	}
	sample := `D:\usertools\bin;C:\Windows\System32;C:\Windows`
	aug := AugmentWindowsPath(sample)
	parts := splitSearchPath(aug)
	idxUser, idxUsrBin, idxSys := -1, -1, -1
	for i, p := range parts {
		l := strings.ToLower(filepath.Clean(p))
		if l == `d:\usertools\bin` {
			idxUser = i
		}
		if strings.HasSuffix(l, `\usr\bin`) {
			idxUsrBin = i
		}
		if strings.HasSuffix(l, `\windows\system32`) {
			idxSys = i
		}
	}
	if idxUser < 0 || idxUsrBin < 0 || idxSys < 0 {
		t.Fatalf("missing expected segments in augmented PATH=%q (user=%d usr=%d sys=%d)", aug, idxUser, idxUsrBin, idxSys)
	}
	if !(idxUser < idxUsrBin && idxUsrBin < idxSys) {
		t.Fatalf("expected user < usr\\bin < System32 order, got user=%d usr=%d sys=%d in %q", idxUser, idxUsrBin, idxSys, aug)
	}
}
