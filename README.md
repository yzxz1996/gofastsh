# gofastsh

A fast, rock-solid **pure-Go (`CGO_ENABLED=0`)** native Windows 10/11 command runner, real POSIX shell engine, SSRF-safe web distiller, and 3-tool MCP server compiled into a single standalone `.exe`.

## Why Go (and how `gofastsh` fixes common stability pitfalls)

1. **Real POSIX Fidelity — Zero Silent Exit-0 Wrong Outputs:** Uses [`mvdan.cc/sh/v3`](https://github.com/mvdan/sh) (`LangBash`) for real parameter expansion (`${var:-default}`, `${#var}`), arithmetic (`$(( ))`), quoting, pipes, and loops, paired with strictly fail-closed Tier-0 built-ins (`rg`, `fd`, `outline`, `slice`, `cat`, `head`, `tail`, `wc`, `diff`, `fetch`). Unknown flags automatically delegate to external binaries instead of silently returning wrong output with exit code `0`.
2. **AV-Clean Win32 Job Object Spawning (`PROC_THREAD_ATTRIBUTE_JOB_LIST`):** Binds child processes atomically into `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE` inside `CreateProcessW` **without** `CREATE_SUSPENDED` + `ResumeThread`, avoiding Process Hollowing antivirus false positives.
3. **Idle-Drain Orphan Pipe Cutoff:** If a background grandchild keeps stdout/stderr open after the main process exits, `gofastsh` finishes draining active bytes and cleanly detaches after `150ms` of silence instead of hanging `25–60s`, while tracking the Job Object in `session` for clean termination.
4. **Write-Barrier-Coherent Workspace Cache:** 16-way sharded bounded cache combining Win32 `ReadDirectoryChangesW` invalidation (with automatic dead-watcher eviction), synchronous write-barrier epochs after external commands/redirections, `os.Stat` `(ModTime, Size)` verification on `ReadFile`, and zero-syscall watched snapshots for bulk scans (`rg`/`outline`/`WalkDirCached`, automatically disabled when watchers are off).
5. **Non-UTF-8 Windows Console Safety:** Zero-copy UTF-8 fast path with automatic Windows ACP/OEM fallback (`CP936`/`GBK`, `GB18030`, `CP950`, `CP932`, `CP949`, `CP1252`).
6. **SSRF-Safe Web Distillation & Error-Preserving Output Filter:** Blocks IMDS (`169.254.169.254`), RFC1918, CGNAT, link-local, DNS rebinding, and cross-origin loopback redirects (while gracefully supporting TUN Fake-IP `198.18.0.0/15` for validated public hostnames), distills HTML to `<8.8 KB` line-numbered structural maps with 1-hour local cache (`--section`, `--query`, `--find`, `--lines`), and preserves stack traces / failing lines when trimming huge outputs.
7. **Lean 3-Tool MCP Server & Non-Intrusive Installer:** Strictly 3 tools (`run`, `run_batch`, `session`, ~1.5 KB schema), optional `--root` canonical path fence, honest local `127.0.0.1` dashboard (`gofastsh ui`), and reversible `.gofastsh.bak` installer with **zero punitive deny hooks**.
8. **Win32 AppContainer Kernel Sandbox (`--sandbox` / `--sandbox --sandbox-net`):** Runs external processes (`cmd`, `powershell`, `python`, `curl`, etc.) inside a real Windows 10/11 AppContainer (`gofastsh.sandbox.v1`, Low Mandatory Level `S-1-16-4096`) with zero Docker and zero VMs — kernel-enforced `Access is denied` outside `--root` and offline by default (`--sandbox-net` requires `--sandbox` and grants `S-1-15-3-1` internet capability while keeping filesystem locked). Clean up workspace ACL anytime with `gofastsh sandbox-revoke <dir>`.
9. **Transparent Shell Shim (`fastsh-sh.exe`) & Full Git Bash Parity:** Drop-in `bash.exe` / `sh.exe` replacement supporting `-c`, `-lc`, `-ec`, `-o pipefail`, `-s`, script files (including `/tmp/...` & `${BASH_SOURCE[0]}` stacks across `source`/nested `source`/functions), native `PIPESTATUS` across pipelines/compound commands/traps, `fd >= 3` redirections (`exec 3>`, `read -u 3`, `3>&1 1>&2 2>&3`, `{fd}>file`, `<>`, `dup2`), numeric `$!` (real Windows OS PID for external background jobs), `$0` (`/usr/bin/bash` or explicit `<arg0>`), Bash identity variables (`$BASH`, `$BASH_VERSION`, `$BASH_VERSINFO`, `$BASH_SUBSHELL`, `$BASHPID`, `$OSTYPE`, `$HOSTTYPE`, `$MACHTYPE`, `$MSYSTEM`, `$SHELL`, `$SHLVL`, `$UID`, `$EUID`, `$HOSTNAME`), virtual POSIX `pwd` / `pwd -P` / `$PWD` / `$HOME` / `~`, `[[ ... ]]` unary & binary path tests (`/tmp/...`, `/d/...`, `/c/...`, `~`, `/usr/bin/...`, `/dev/null`, `C:\...`, `-x` for `.exe`/`#!`), positional params (`$1`, `$2`), `--version`, full `stdin` piping/heredocs, live streaming output, automatic `<Git>\usr\bin` PATH & `#!` shebang resolution, AST fail-closed fallback to real Git Bash (for `<(...)` process substitution, `extglob`, `mapfile`, login profiles), and interactive TTY passthrough. Point `CLAUDE_CODE_GIT_BASH_PATH`, `OPENCODE_GIT_BASH_PATH`, or OpenCode's `"shell"` config key at `fastsh-sh.exe` (`GOFASTSH_SHIM_PASSTHROUGH=1` bypasses directly to real Git Bash).
10. **Near-Zero-Overhead Engine & MCP Hot Path:** Pooled `*interp.Runner` (guarded by runtime background-job tracking) + `syntax.Parser` + bounded AST cache, immutable `O(1)` `fastEnviron` snapshot, write-barrier-verified `cwd` cache, O(1) zero-alloc ring-buffer + async buffered telemetry (`NewAsyncStore`), single-pass MCP `tools/call` decoding & direct JSON encoding, pre-serialized discovery/list/ping responses, and zero-alloc `CollapseProgress` fast path:
    - In-process Bash engine: **`1.39 µs/op`** (`601 B`, 13 allocs) single-threaded / **`460 ns/op`** (`2.17M cmd/s`) parallel.
    - In-process MCP `tools/call`: **`2.69 µs/op`** (`1,444 B`, 29 allocs).
    - Live `gofastsh.exe mcp` over Windows stdio pipes: **`29.6 µs` p50 (`25,666 QPS`)** for `tools/call` `echo hi`, **`31.0 µs` p50 (`23,652 QPS`)** for cached `cat`, **`12.9 µs` p50 (`37,983 QPS`)** for `tools/list`, **`134,369 QPS`** (`3.72 ms`) for 500x pipelined concurrent burst.
    - Cold-start `fastsh-sh.exe -c 'echo hi'`: **`7.72 ms` p50** (on par with native Windows `cmd.exe`'s `7.71 ms`; **2.71x faster** than Git Bash `20.93 ms` and **22x faster** than PowerShell `176.3 ms`).

## Quickstart

```powershell
# Build standalone static Windows binaries (no CGO / no gcc needed)
$env:CGO_ENABLED="0"
go build -trimpath -ldflags="-s -w" -o gofastsh.exe ./cmd/gofastsh
go build -trimpath -ldflags="-s -w" -o fastsh-sh.exe ./cmd/fastsh-sh

# Run live hardware & stability self-diagnostics
.\gofastsh.exe doctor

# Run an untrusted command inside the real Win32 AppContainer kernel sandbox (offline)
.\gofastsh.exe run --root D:\path\to\project --sandbox "cmd /c type README.md"

# Use fastsh-sh.exe as a transparent bash replacement (e.g. for Claude Code)
$env:CLAUDE_CODE_GIT_BASH_PATH = "C:\path\to\gofastsh\fastsh-sh.exe"
.\fastsh-sh.exe -lc 'echo $((6 * 7))'

# Run POSIX commands, Tier-0 search/outline, or warm PowerShell/Git Bash
.\gofastsh.exe run "echo $(( 2 + 3 * 4 ))"
.\gofastsh.exe run "outline --match 'func New' internal"
.\gofastsh.exe run --shell gitbash "uname -a"
.\gofastsh.exe batch "fd -e go internal | wc -l" "git --version" "go version"

# Smart web fetch & cached section drilldown
.\gofastsh.exe run "fetch https://raw.githubusercontent.com/QwinkleTee/fastsh/main/README.md"
.\gofastsh.exe run "fetch --section Security https://raw.githubusercontent.com/QwinkleTee/fastsh/main/README.md"

# Preview safe MCP installation (Antigravity, Claude Code, Cursor, Codex, OpenCode)
.\gofastsh.exe install --dry-run

# Wire OpenCode MCP server (+ optional progressive-disclosure Agent Skill)
.\gofastsh.exe install --only opencode --with-skill
opencode mcp list

# Optional: accelerate OpenCode's built-in bash tool transparently via fastsh-sh.exe
$env:OPENCODE_GIT_BASH_PATH = "C:\path\to\gofastsh\fastsh-sh.exe"

# Local honest observability dashboard (127.0.0.1 only)
.\gofastsh.exe ui
```

## OpenCode V2 Integration

`gofastsh` is built natively for **OpenCode V2** (while remaining compatible with OpenCode `1.19+` and offering `--only opencode-v1` for older V1 builds):

1. **Native V2 MCP Server (`gofastsh install --only opencode`):**
   - Writes the canonical V2 `mcp.servers.gofastsh` entry (`Mcp.LocalConfigEncoded`) into `%USERPROFILE%\.config\opencode\opencode.json` with `type: "local"`, `codemode: false` (exposes 3 ultra-lean tools directly without Code Mode JS wrapper overhead), `protocol: "auto"`, and structured `timeout: { startup: 30000, catalog: 30000, execution: 120000 }`.
   - Automatically migrates any legacy flat `mcp.gofastsh` entry into `mcp.servers.gofastsh` while preserving all other MCP servers and `$schema`, safely parsing JSONC comments/trailing commas on read (writing normalized JSON after creating an atomic `.gofastsh.bak` backup).
   - **Native MCP `2026-07-28` + Legacy Dual Protocol:** Implements stateless `server/discover` (`resultType: "complete"`, `supportedVersions: ["2026-07-28"]`, `instructions`, `ttlMs`, `cacheScope: "public"`), concurrent non-blocking `tools/call` dispatch + `notifications/cancelled`, and classic `initialize` (`2024-11-05`..`2025-11-25`) — eliminating V2's extra probe process on startup and unlocking V2 shared connection pooling (`"pool": true` with fixed `"cwd": "~"` if desired).
   - **Zero JS plugin required:** Because `gofastsh` integrates via pure stdio MCP + `fastsh-sh.exe`, there is no V1 `@opencode-ai/plugin` code to break when upgrading to V2.
2. **Optional Agent Skill (`--with-skill`):** Writes a compact progressive-disclosure skill at `%USERPROFILE%\.config\opencode\skills\gofastsh\SKILL.md` (auto-discovered in both OpenCode V1 and V2). Automatically removed on `gofastsh uninstall --only opencode`.
3. **Transparent Shell Acceleration (`fastsh-sh.exe`):** Set `$env:OPENCODE_GIT_BASH_PATH = "C:\path\to\gofastsh\fastsh-sh.exe"` or `"shell": "C:\\path\\to\\gofastsh\\fastsh-sh.exe"` in `opencode.json` to accelerate OpenCode V2's built-in `shell` tool in-process; interactive terminal/TTY sessions automatically delegate to real Git Bash.
4. **Legacy Pre-1.19 Fallback:** Use `gofastsh install --only opencode-v1` if running an older OpenCode V1 release that does not recognize `mcp.servers`.

> **Note:** OpenCode loads `opencode.json` and global skills at startup — restart OpenCode after running `install` or `uninstall`.

## Architecture

```text
cmd/gofastsh/         CLI & MCP wiring entry point
cmd/fastsh-sh/        Transparent POSIX/Bash drop-in shell shim binary
third_party/mvdan-sh/ Vendored mvdan.cc/sh/v3 runtime (PIPESTATUS, BASH_SOURCE, fd>=3, numeric $!, Runner pooling)
internal/types/       Frozen shared interfaces & data contracts
internal/fence/       Canonical symlink/junction-aware --root path fence
internal/winproc/     AV-clean Win32 Job Objects, AppContainer kernel sandbox, Idle-Drain pipe cutoff, CP936/GBK decoder, Warm Shell Pool
internal/cache/       16-way sharded bounded cache + ReadDirectoryChangesW + write-barrier epochs
internal/shell/       POSIX engine, fail-closed Tier-0 built-ins, pooled Runner & parallel RunBatch
internal/shim/        Bash CLI argument parser, AST fail-closed Git Bash fallback, and stdio passthrough
internal/digest/      ANSI/progress filter, error-preserving trim + spill, HTML->Markdown & SmartDigest
internal/web/         SSRF-guarded HTTP fetcher + 1-hour LRU/disk cache
internal/metrics/     Honest local JSONL + O(1) ring-buffer telemetry store (sync/write-only/async modes)
internal/mcp/         3-tool dual-protocol JSON-RPC 2.0 stdio MCP server
internal/doctor/      Live benchmark & stability diagnostics
internal/ui/          127.0.0.1 CSRF-protected observability dashboard
internal/install/     Reversible backup-first MCP config installer
```

## License

`gofastsh` is released under the [MIT License](LICENSE). Vendored runtime packages under `third_party/mvdan-sh/` retain their original [BSD-3-Clause License](third_party/mvdan-sh/LICENSE).
