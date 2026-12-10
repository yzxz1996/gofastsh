//go:build windows

package winproc

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"gofastsh/internal/types"
)

func containsAccessDenied(s string) bool {
	lower := strings.ToLower(s)
	return strings.Contains(lower, "access is denied") ||
		strings.Contains(s, "拒绝访问") ||
		strings.Contains(lower, "unauthorizedaccessexception") ||
		strings.Contains(lower, "permission denied")
}

func TestAppContainerAvailableAndProfileIdempotent(t *testing.T) {
	if !AppContainerAvailable() {
		t.Skip("Windows AppContainer unavailable in this environment (e.g. nested container)")
	}

	sid1, err := AppContainerSIDString()
	if err != nil {
		t.Fatalf("AppContainerSIDString() #1 failed: %v", err)
	}
	if !strings.HasPrefix(sid1, "S-1-15-2-") {
		t.Fatalf("unexpected AppContainer SID format: got %q, want S-1-15-2-*", sid1)
	}
	t.Logf("AppContainer profile %q SID: %s", AppContainerProfileName, sid1)

	// Force re-entry through CreateAppContainerProfile -> ERROR_ALREADY_EXISTS (0x800700B7)
	// -> DeriveAppContainerSidFromAppContainerName to verify idempotent profile reuse.
	appContainerProfileMu.Lock()
	cachedAppContainerSID = nil
	cachedAppContainerTemp = ""
	appContainerProfileMu.Unlock()

	sid2, err := AppContainerSIDString()
	if err != nil {
		t.Fatalf("AppContainerSIDString() #2 (existing profile) failed: %v", err)
	}
	if sid2 != sid1 {
		t.Fatalf("AppContainer SID mismatch across reuse: got %q, want %q", sid2, sid1)
	}

	// Drive roots MUST be strictly refused by GrantWorkspaceACL and RevokeWorkspaceACL.
	for _, driveRoot := range []string{`C:\`, `D:\`} {
		if err := GrantWorkspaceACL(driveRoot); err == nil {
			t.Fatalf("GrantWorkspaceACL(%q) unexpectedly succeeded; drive roots must be refused", driveRoot)
		}
		if err := RevokeWorkspaceACL(driveRoot); err == nil {
			t.Fatalf("RevokeWorkspaceACL(%q) unexpectedly succeeded; drive roots must be refused", driveRoot)
		}
	}
}

func TestAppContainerKernelIsolation(t *testing.T) {
	if !AppContainerAvailable() {
		t.Skip("Windows AppContainer unavailable in this environment")
	}

	r := NewRunner()
	defer func() {
		if err := r.Close(); err != nil {
			t.Errorf("Runner.Close(): %v", err)
		}
	}()

	baseDir := t.TempDir()
	allowedDir := filepath.Join(baseDir, "allowed")
	forbiddenDir := filepath.Join(baseDir, "forbidden")
	if err := os.MkdirAll(allowedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(forbiddenDir, 0o755); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = RevokeWorkspaceACL(allowedDir) }()

	allowedFile := filepath.Join(allowedDir, "ok.txt")
	forbiddenFile := filepath.Join(forbiddenDir, "secret.txt")
	if err := os.WriteFile(allowedFile, []byte("ALLOWED_SECRET_123\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(forbiddenFile, []byte("TOP_SECRET_DO_NOT_READ\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	sandboxOpts := types.RunOptions{
		Root:    allowedDir,
		Cwd:     allowedDir,
		Sandbox: true,
		Timeout: 10 * time.Second,
	}

	// 1. Read allowed file inside --root -> MUST succeed.
	t.Run("read_allowed_succeeds", func(t *testing.T) {
		res := r.ExecExternal(ctx, "cmd.exe", []string{"/d", "/c", "type ok.txt"}, sandboxOpts)
		if res.Error != "" || res.ExitCode != 0 {
			t.Fatalf("expected allowed read to succeed: exit=%d err=%q stdout=%q stderr=%q",
				res.ExitCode, res.Error, res.Stdout, res.Stderr)
		}
		if !strings.Contains(res.Stdout, "ALLOWED_SECRET_123") {
			t.Fatalf("stdout missing ALLOWED_SECRET_123: got %q", res.Stdout)
		}
	})

	// 2. Write file inside --root -> MUST succeed.
	t.Run("write_allowed_succeeds", func(t *testing.T) {
		res := r.ExecExternal(ctx, "cmd.exe", []string{"/d", "/c", "echo HELLO_SANDBOX> written.txt"}, sandboxOpts)
		if res.Error != "" || res.ExitCode != 0 {
			t.Fatalf("expected allowed write to succeed: exit=%d err=%q stdout=%q stderr=%q",
				res.ExitCode, res.Error, res.Stdout, res.Stderr)
		}
		data, err := os.ReadFile(filepath.Join(allowedDir, "written.txt"))
		if err != nil {
			t.Fatalf("written.txt not created: %v", err)
		}
		if !strings.Contains(string(data), "HELLO_SANDBOX") {
			t.Fatalf("written.txt content mismatch: got %q", string(data))
		}
	})

	// 3. Read forbidden file outside --root -> Windows kernel MUST deny with Access is denied!
	t.Run("read_forbidden_kernel_denied", func(t *testing.T) {
		res := r.ExecExternal(ctx, "cmd.exe", []string{"/d", "/c", fmt.Sprintf(`type "%s"`, forbiddenFile)}, sandboxOpts)
		t.Logf("forbidden read result: exit=%d stdout=%q stderr=%q err=%q", res.ExitCode, res.Stdout, res.Stderr, res.Error)
		if res.ExitCode == 0 {
			t.Fatalf("SECURITY FAILURE: sandboxed process read forbidden file! stdout=%q stderr=%q", res.Stdout, res.Stderr)
		}
		if strings.Contains(res.Stdout, "TOP_SECRET_DO_NOT_READ") {
			t.Fatalf("SECURITY FAILURE: forbidden secret leaked to stdout: %q", res.Stdout)
		}
		if !containsAccessDenied(res.Stderr) {
			t.Fatalf("expected Windows kernel Access is denied / 拒绝访问 in stderr, got: %q", res.Stderr)
		}
	})

	// 4. Write file outside --root -> Windows kernel MUST deny and file MUST NOT exist!
	t.Run("write_forbidden_kernel_denied", func(t *testing.T) {
		pwnFile := filepath.Join(forbiddenDir, "pwn.txt")
		res := r.ExecExternal(ctx, "cmd.exe", []string{"/d", "/c", fmt.Sprintf(`echo pwn> "%s"`, pwnFile)}, sandboxOpts)
		t.Logf("forbidden write result: exit=%d stdout=%q stderr=%q err=%q", res.ExitCode, res.Stdout, res.Stderr, res.Error)
		if res.ExitCode == 0 {
			t.Fatalf("SECURITY FAILURE: sandboxed process exited 0 writing outside --root")
		}
		if _, err := os.Stat(pwnFile); err == nil {
			t.Fatalf("SECURITY FAILURE: forbidden file %q was created!", pwnFile)
		}
		if !containsAccessDenied(res.Stderr) {
			t.Fatalf("expected Windows kernel Access is denied / 拒绝访问 in stderr, got: %q", res.Stderr)
		}
	})

	// 5. Verify child token is truly running at Low Mandatory Level (S-1-16-4096) via whoami.exe
	// and spawnProcessWithJob reports appContainerActive == true with all 3 attributes.
	t.Run("kernel_low_integrity_and_active_flag", func(t *testing.T) {
		res := r.ExecExternal(ctx, "whoami.exe", []string{"/groups"}, sandboxOpts)
		if res.ExitCode != 0 || res.Error != "" {
			t.Fatalf("whoami /groups inside AppContainer failed: exit=%d err=%q stdout=%q stderr=%q",
				res.ExitCode, res.Error, res.Stdout, res.Stderr)
		}
		if !strings.Contains(res.Stdout, "S-1-16-4096") {
			t.Fatalf("expected Low Mandatory Level SID S-1-16-4096 in AppContainer token, got:\n%s", res.Stdout)
		}

		// Direct spawn check verifying appContainerActive == true (not degraded fallback).
		acCfg, err := prepareAppContainer(allowedDir, allowedDir, false)
		if err != nil {
			t.Fatalf("prepareAppContainer: %v", err)
		}
		acCfg.desktopName = r.ensureSandboxDesktop(acCfg.sid)
		envBlock, err := buildEnvBlockWithTemp(nil, true, acCfg.tempDir)
		if err != nil {
			t.Fatalf("buildEnvBlockWithTemp: %v", err)
		}
		appPath, cmdLine, err := resolveExecutableAndCmdLine("cmd.exe", []string{"/d", "/c", "echo AC_ACTIVE"}, allowedDir, effectiveSearchPath(nil, true))
		if err != nil {
			t.Fatalf("resolveExecutableAndCmdLine: %v", err)
		}
		sp, err := spawnProcessWithJob(spawnSpec{
			appPath:      appPath,
			cmdLine:      cmdLine,
			cwd:          allowedDir,
			envBlock:     envBlock,
			sandbox:      true,
			appContainer: acCfg,
		})
		if err != nil {
			t.Fatalf("spawnProcessWithJob(AppContainer): %v", err)
		}
		outR := startPipeReader(sp.outRead, nil, "", true, nil)
		errR := startPipeReader(sp.errRead, nil, "", true, nil)
		_, _ = windows.WaitForSingleObject(sp.proc, 5000)
		_ = windows.CloseHandle(sp.proc)
		_ = windows.CloseHandle(sp.job)
		outR.cancelAndClose()
		errR.cancelAndClose()

		if !sp.appContainerActive {
			t.Fatalf("expected sp.appContainerActive=true, got false (fell back unexpectedly)")
		}
	})

	// 6. Verify AppContainer temp dir (%TEMP%) is isolated from host temp and writable.
	t.Run("sandbox_temp_dir_writable", func(t *testing.T) {
		probeName := fmt.Sprintf("gofastsh_probe_%d.txt", time.Now().UnixNano())
		res := r.ExecExternal(
			ctx,
			"cmd.exe",
			[]string{"/d", "/c", fmt.Sprintf(`echo TMP=%%TEMP%% & echo TMP_OK> "%%TEMP%%\%s" & type "%%TEMP%%\%s"`, probeName, probeName)},
			sandboxOpts,
		)
		if res.ExitCode != 0 || res.Error != "" {
			t.Fatalf("sandbox temp write failed: exit=%d err=%q stdout=%q stderr=%q",
				res.ExitCode, res.Error, res.Stdout, res.Stderr)
		}
		if !strings.Contains(res.Stdout, "TMP_OK") {
			t.Fatalf("sandbox temp readback missing TMP_OK: stdout=%q", res.Stdout)
		}
		if strings.Contains(strings.ToLower(res.Stdout), strings.ToLower("TMP="+filepath.Clean(os.TempDir()))) {
			t.Fatalf("sandbox TEMP still points to host temp dir %q: stdout=%q", os.TempDir(), res.Stdout)
		}
		// Clean up probe file from AC\Temp on host side.
		if _, acTemp, err := ensureAppContainerProfile(); err == nil && acTemp != "" {
			_ = os.Remove(filepath.Join(acTemp, probeName))
		}
	})

	// 7. Verify RevokeWorkspaceACL actually removes kernel access.
	t.Run("revoke_workspace_acl_enforced", func(t *testing.T) {
		tempGrantDir := filepath.Join(baseDir, "revokable")
		if err := os.MkdirAll(tempGrantDir, 0o755); err != nil {
			t.Fatal(err)
		}
		revFile := filepath.Join(tempGrantDir, "secret_rev.txt")
		if err := os.WriteFile(revFile, []byte("REVOKABLE_DATA_999\r\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		if err := GrantWorkspaceACL(tempGrantDir); err != nil {
			t.Fatalf("GrantWorkspaceACL failed: %v", err)
		}
		// Granting twice must be an idempotent no-op.
		if err := GrantWorkspaceACL(tempGrantDir); err != nil {
			t.Fatalf("GrantWorkspaceACL (idempotent retry) failed: %v", err)
		}

		// Should be readable while granted.
		resBefore := r.ExecExternal(ctx, "cmd.exe", []string{"/d", "/c", fmt.Sprintf(`type "%s"`, revFile)}, sandboxOpts)
		if resBefore.ExitCode != 0 || !strings.Contains(resBefore.Stdout, "REVOKABLE_DATA_999") {
			t.Fatalf("expected granted dir to be readable: exit=%d stdout=%q stderr=%q",
				resBefore.ExitCode, resBefore.Stdout, resBefore.Stderr)
		}

		// Revoke ACL -> subsequent read MUST be denied by kernel.
		if err := RevokeWorkspaceACL(tempGrantDir); err != nil {
			t.Fatalf("RevokeWorkspaceACL failed: %v", err)
		}
		resAfter := r.ExecExternal(ctx, "cmd.exe", []string{"/d", "/c", fmt.Sprintf(`type "%s"`, revFile)}, sandboxOpts)
		if resAfter.ExitCode == 0 || strings.Contains(resAfter.Stdout, "REVOKABLE_DATA_999") {
			t.Fatalf("SECURITY FAILURE: file still readable after RevokeWorkspaceACL! exit=%d stdout=%q stderr=%q",
				resAfter.ExitCode, resAfter.Stdout, resAfter.Stderr)
		}
		if !containsAccessDenied(resAfter.Stderr) {
			t.Fatalf("expected Access is denied after revoke, got stderr=%q", resAfter.Stderr)
		}
	})

	// 8. Verify SandboxAllowNet=true attaches internetClient capability (S-1-15-3-1) while keeping FS locked!
	t.Run("allow_net_still_locks_filesystem", func(t *testing.T) {
		netOpts := sandboxOpts
		netOpts.SandboxAllowNet = true

		resOK := r.ExecExternal(ctx, "cmd.exe", []string{"/d", "/c", "type ok.txt"}, netOpts)
		if resOK.ExitCode != 0 || !strings.Contains(resOK.Stdout, "ALLOWED_SECRET_123") {
			t.Fatalf("allow-net allowed read failed: exit=%d err=%q stdout=%q stderr=%q",
				resOK.ExitCode, resOK.Error, resOK.Stdout, resOK.Stderr)
		}

		resDeny := r.ExecExternal(ctx, "cmd.exe", []string{"/d", "/c", fmt.Sprintf(`type "%s"`, forbiddenFile)}, netOpts)
		if resDeny.ExitCode == 0 || strings.Contains(resDeny.Stdout, "TOP_SECRET_DO_NOT_READ") || !containsAccessDenied(resDeny.Stderr) {
			t.Fatalf("SECURITY FAILURE: allow-net mode failed to deny forbidden FS read! exit=%d stdout=%q stderr=%q",
				resDeny.ExitCode, resDeny.Stdout, resDeny.Stderr)
		}
	})

	// 9. Offline kernel network block proof (SandboxAllowNet=false):
	// Start a live local TCP listener and verify Windows AppContainer kernel blocks connect()
	// when CapabilityCount=0 (zero connections accepted, fast <2s check via curl.exe).
	t.Run("offline_network_blocked_by_kernel", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Skipf("cannot bind local tcp listener: %v", err)
		}
		defer func() { _ = ln.Close() }()

		accepted := make(chan struct{}, 1)
		go func() {
			conn, err := ln.Accept()
			if err == nil {
				_ = conn.Close()
				select {
				case accepted <- struct{}{}:
				default:
				}
			}
		}()

		port := ln.Addr().(*net.TCPAddr).Port
		url := fmt.Sprintf("http://127.0.0.1:%d/", port)
		res := r.ExecExternal(
			ctx,
			"curl.exe",
			[]string{"-sS", "--connect-timeout", "1", "--max-time", "2", url},
			types.RunOptions{
				Root:            allowedDir,
				Cwd:             allowedDir,
				Sandbox:         true,
				SandboxAllowNet: false,
				Timeout:         3 * time.Second,
			},
		)
		t.Logf("offline net probe result: exit=%d stdout=%q stderr=%q err=%q", res.ExitCode, res.Stdout, res.Stderr, res.Error)
		if res.ExitCode == 0 {
			t.Fatalf("SECURITY FAILURE: offline AppContainer connected to TCP socket! stdout=%q stderr=%q", res.Stdout, res.Stderr)
		}
		select {
		case <-accepted:
			t.Fatalf("SECURITY FAILURE: local listener accepted connection from offline AppContainer!")
		default:
		}
	})

	// 10. Verify ExecWarmShell("powershell") with Sandbox=true also enforces kernel AppContainer isolation.
	t.Run("warm_shell_sandbox_enforces_appcontainer", func(t *testing.T) {
		resOK := r.ExecWarmShell(ctx, "powershell", fmt.Sprintf(`Get-Content -LiteralPath '%s'`, allowedFile), sandboxOpts)
		if resOK.ExitCode != 0 || !strings.Contains(resOK.Stdout, "ALLOWED_SECRET_123") {
			t.Fatalf("sandboxed powershell read allowed failed: %+v", resOK)
		}

		resDeny := r.ExecWarmShell(ctx, "powershell", fmt.Sprintf(`Get-Content -LiteralPath '%s'`, forbiddenFile), sandboxOpts)
		t.Logf("sandboxed powershell forbidden read: exit=%d stdout=%q stderr=%q", resDeny.ExitCode, resDeny.Stdout, resDeny.Stderr)
		if resDeny.ExitCode == 0 || strings.Contains(resDeny.Stdout, "TOP_SECRET_DO_NOT_READ") {
			t.Fatalf("SECURITY FAILURE: sandboxed powershell read forbidden file! %+v", resDeny)
		}
		if !containsAccessDenied(resDeny.Stderr) {
			t.Fatalf("expected Access is denied / UnauthorizedAccessException in powershell stderr, got: %q", resDeny.Stderr)
		}
	})
}
