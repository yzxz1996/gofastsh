<div align="center">

# gofastsh

**Near-zero-overhead Windows POSIX shell engine, AppContainer sandbox, drop-in `bash` shim & 3-tool MCP server — in pure Go.**

[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![CGO](https://img.shields.io/badge/CGO-0%20(Pure%20Go)-brightgreen)]()
[![Platform](https://img.shields.io/badge/Platform-Windows%2010%2F11%20amd64-0078D6?logo=windows&logoColor=white)]()
[![MCP](https://img.shields.io/badge/MCP-Stdio%20JSON--RPC%202.0-6E56CF)]()
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

**English** | [简体中文](README_CN.md)

*`1.39 µs` in-process Bash · `134,369 QPS` MCP stdio burst · `7.72 ms` cold-start shim (matching `cmd.exe`) · Zero Docker, Zero C/C++ toolchain*

</div>

---

## Why `gofastsh`?

AI coding agents and developer workflows on Windows pay a brutal tax on every shell call: **20–25 ms** per Git Bash spawn, **170–250 ms** per PowerShell spawn, silent `CP936/GBK` mojibake, orphaned grandchild pipes that hang for 30+ seconds, and antivirus false positives from naive process-suspension wrappers.

`gofastsh` solves all of them in two standalone static Windows binaries (`gofastsh.exe` and `fastsh-sh.exe`) with **real Bash fidelity** and **kernel-level isolation**:

- **Real POSIX/Bash Semantics, Zero Silent Exit-0 Wrong Outputs:** Powered by a vendored & extended [`mvdan.cc/sh/v3`](https://github.com/mvdan/sh) (`LangBash`) runtime with native `PIPESTATUS`, `BASH_SOURCE` call stacks, `fd >= 3` redirections (`exec 3>`, `read -u 3`, `3>&1 1>&2 2>&3`, `{fd}>file`, `<>`), numeric OS `$!` PIDs, virtual POSIX paths (`$PWD`, `$HOME`, `~`, `/tmp`, `[[ ... ]]`), and **fail-closed** Tier-0 built-ins (`rg`, `fd`, `outline`, `slice`, `cat`, `head`, `tail`, `wc`, `diff`, `fetch`).
- **AV-Clean Win32 Job Objects & Orphan Pipe Cutoff:** Spawns external commands atomically into `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE` via `PROC_THREAD_ATTRIBUTE_JOB_LIST` (no `CREATE_SUSPENDED` + `ResumeThread` Process Hollowing pattern), and cleanly detaches orphaned grandchild pipes after `150 ms` of idle silence.
- **Native Win32 AppContainer Kernel Sandbox (`--sandbox`):** Real Windows 10/11 Low Mandatory Level kernel sandboxing (`S-1-16-4096`) with **zero Docker and zero VMs** — filesystem locked to `--root` and offline by default (`--sandbox-net` opts into outbound internet).
- **Drop-In Transparent `bash` Shim (`fastsh-sh.exe`):** Point `CLAUDE_CODE_GIT_BASH_PATH` or any tool's bash path directly at `fastsh-sh.exe`. Standard scripts execute in-process at `cmd.exe` cold-start speed; exotic GNU Bash constructs (`<(...)`, `extglob`, `mapfile`, interactive TTYs) fail closed transparently to real Git Bash.

---

## Performance Benchmarks

Measured on **Windows 11 · AMD Ryzen 7 9700X (8C/16T) · Go 1.26.8 (`CGO_ENABLED=0`)**:

### Cold-Start Latency (`echo hi`, 25 runs after warmup)

| Shell / Runner | p50 | p95 | Relative Speed |
|---|---:|---:|---|
| **`fastsh-sh.exe -c 'echo hi'`** | **`7.72 ms`** | **`8.57 ms`** | **On par with `cmd.exe` · 2.71× faster than Git Bash · 22.8× faster than PowerShell** |
| Windows `cmd.exe /d /c echo hi` | `7.71 ms` | `8.42 ms` | Native OS `CreateProcessW` baseline |
| Git Bash (`bash.exe -c 'echo hi'`) | `20.93 ms` | `21.62 ms` | MSYS2/Cygwin fork emulation overhead |
| Windows PowerShell (`-NoLogo -NoProfile`) | `176.3 ms` | — | .NET CLR cold startup (`gofastsh doctor` baseline) |

### In-Process Engine & Live Stdio MCP Throughput

| Workload | Latency | Throughput / Allocs |
|---|---|---|
| In-process `Engine.Run("echo hi")` (1 thread) | **`1.39 µs/op`** | `601 B/op` · `13 allocs/op` |
| In-process `Engine.Run("echo hi")` (16 threads) | **`460 ns/op`** | **`2.17M cmd/s`** |
| In-process `Engine.Run("cat ...")` (warm cache) | **`13.7 µs/op`** | `2,636 B/op` · `30 allocs/op` |
| In-process MCP `tools/call` (`echo hi`) | **`2.69 µs/op`** | `1,444 B/op` · `29 allocs/op` |
| Live `gofastsh.exe mcp` `tools/call` `echo hi` (1000× stdio) | **`29.6 µs` p50** | **`25,666 QPS`** |
| Live `gofastsh.exe mcp` `tools/call` cached `cat` (500× stdio) | **`31.0 µs` p50** | **`23,652 QPS`** |
| Live `gofastsh.exe mcp` `tools/list` (500× stdio) | **`12.9 µs` p50** | **`37,983 QPS`** |
| Live `gofastsh.exe mcp` 500× pipelined concurrent burst | **`3.72 ms` total** | **`134,369 QPS`** |

---

## Comparison: `gofastsh` (Go) vs Rust-Based Shell Runners (e.g. `fastsh`)

`gofastsh` was inspired by the vision of Rust-based Windows agent shell accelerators such as [`QwinkleTee/fastsh`](https://github.com/QwinkleTee/fastsh), but deliberately chose **pure Go** to optimize for **POSIX correctness, Windows kernel/AV stability, build simplicity, and concurrent MCP throughput**.

| Dimension | `gofastsh` (Pure Go) | Rust `fastsh` / Custom Rust Runners |
|---|---|---|
| **Shell Parser & Bash Fidelity** | Real AST interpreter (`mvdan.cc/sh/v3` `LangBash`) with `PIPESTATUS`, `BASH_SOURCE` stack, `fd >= 3`, numeric `$!`, `[[ ... ]]`, virtual POSIX `$PWD`/`$HOME`, plus **AST fail-closed fallback** to Git Bash | Often custom/partial parsers or heuristic built-ins; complex quoting, parameter expansion, `fd >= 3`, or nested pipelines risk silent exit-0 wrong outputs |
| **Built-in Fallback Policy** | **Strictly fail-closed**: unknown flags/modes immediately delegate to the real external binary (`rg`, `grep`, `cat`, `diff`, etc.) | Partial flag coverage can silently ignore unrecognized flags or diverge from GNU behavior |
| **Win32 Process & AV Safety** | Atomic `PROC_THREAD_ATTRIBUTE_JOB_LIST` + `HANDLE_LIST` inside `CreateProcessW` — **zero** `CREATE_SUSPENDED` / `ResumeThread` (avoids Process Hollowing AV alerts) | Commonly relies on `CREATE_SUSPENDED` + `AssignProcessToJobObject` + `ResumeThread` (frequently flagged by Windows AV heuristics) or lacks Job Object process-tree cleanup |
| **Orphan Grandchild Pipe Hangs** | Built-in **150 ms idle-drain cutoff** + tracked Job Object session table (`session` tool) | Background grandchildren holding stdout/stderr handles often stall callers until timeout |
| **Kernel Sandboxing** | Native Windows 10/11 **AppContainer** (`--sandbox` / `--sandbox-net`), offline by default, zero Docker/VM | Usually path-prefix checks only or requires external container/sandbox tooling |
| **Cache Coherence** | 16-way sharded bounded cache + Win32 `ReadDirectoryChangesW` (auto-evicting dead watchers) + synchronous write-barrier epochs + `os.Stat` verification | Simple TTL/mtime caches or no cross-command write barrier, risking stale reads right after external writes |
| **Build & Toolchain** | `CGO_ENABLED=0 go build` in **~1–2 s**, zero C/C++/MSVC dependencies | Requires MSVC Build Tools + LLVM linker; cold release compiles take minutes |
| **MCP Concurrency Model** | Native goroutines + pooled `*interp.Runner` + O(1) ring-buffer async telemetry (`134K QPS` pipelined burst, zero async-ecosystem split) | `tokio` async runtime + blocking Win32 FFI bridging (`spawn_blocking`) adds architectural complexity |
| **Where Rust Still Wins** | Go binaries include the Go runtime (`~10 MB` per static `.exe`) and use GC | Rust produces smaller binaries (`~2–4 MB`) with zero-GC deterministic latency for multi-GB streaming workloads (e.g. native `ripgrep`/`fd`, which `gofastsh` happily delegates to!) |

---

## Core Architecture

```mermaid
flowchart LR
    Caller["AI Agent / CLI / Editor"] --> Entry["gofastsh.exe (CLI & MCP) / fastsh-sh.exe (Shim)"]
    Entry --> Gate{"AST Pre-Check & Policy"}
    Gate -- "Exotic GNU Bash & no --root/--sandbox" --> GitBash["Real Git Bash Passthrough"]
    Gate -- "Standard POSIX/Bash" --> Tier0["Tier-0: Pooled mvdan/sh + Fail-Closed Built-ins + WorkspaceCache"]
    Tier0 -- "--shell powershell | gitbash" --> Tier1["Tier-1: Persistent Warm Shell Pool"]
    Tier0 -- "External command / unknown flag" --> Tier2["Tier-2: Win32 Job Object + AppContainer Sandbox + Idle-Drain Cutoff"]
    Tier2 -- "Sync Write Barrier" --> Tier0
    Tier0 --> Filter["ANSI/Progress Filter + Error-Preserving Trim & Spill + GBK Decode"]
```

### Key Features

1. **Fail-Closed Tier-0 Built-ins:** `rg`, `fd`, `outline`, `slice`, `cat`, `head`, `tail`, `wc`, `diff`, `basename`, `dirname`, `date`, `whoami`, `hostname`, `env`, `printenv`, `fetch` — backed by a 16-way sharded `WorkspaceCache` with synchronous write barriers.
2. **Non-UTF-8 Windows Console Safety:** Zero-copy UTF-8 fast path with automatic Windows ACP/OEM fallback (`CP936`/`GBK`, `GB18030`, `CP950`, `CP932`, `CP949`, `CP1252`).
3. **SSRF-Safe Web Distiller (`fetch`):** Blocks cloud IMDS (`169.254.169.254`), RFC1918, CGNAT, link-local, DNS rebinding, and cross-origin loopback redirects (while supporting TUN Fake-IP `198.18.0.0/15` for validated public hostnames), distilling HTML into `<8.8 KB` line-numbered structural maps with 1-hour local cache (`--section`, `--query`, `--find`, `--lines`).
4. **Error-Preserving Output Filter:** Strips ANSI escapes, collapses progress-bar spam with a zero-alloc fast path, preserves head + error/stacktrace lines + tail when capping huge outputs, and spills full raw logs to disk.
5. **Ultra-Lean 3-Tool MCP Server:** Exposes strictly 3 tools (`run`, `run_batch`, `session`; ~1.5 KB total schema, zero `anyOf`/`oneOf` bloat), supports concurrent non-blocking `tools/call` + `notifications/cancelled`, optional `--root` canonical path fencing, local `127.0.0.1` observability dashboard (`gofastsh ui`), and reversible `.gofastsh.bak` MCP wiring (`gofastsh install`) with **zero punitive deny hooks**.

---

## Quickstart

### 1. Build Static Binaries (Pure Go, No CGO / MSVC Needed)

```powershell
$env:CGO_ENABLED = "0"
go build -trimpath -ldflags="-s -w" -o gofastsh.exe ./cmd/gofastsh
go build -trimpath -ldflags="-s -w" -o fastsh-sh.exe ./cmd/fastsh-sh
```

### 2. Verify Stability & Benchmarks on Your Machine

```powershell
.\gofastsh.exe doctor
```

Runs 5 live hardware checks: 50× micro-command benchmark vs cold PowerShell, POSIX fidelity, write-barrier cache coherence, CP936/GBK decoding, orphan grandchild pipe-stall recovery, and AppContainer sandbox availability.

### 3. Run Commands, Batches, Web Fetch & Kernel Sandbox

```powershell
# Tier-0 POSIX & built-in code exploration
.\gofastsh.exe run "echo $(( 2 + 3 * 4 ))"
.\gofastsh.exe run "outline --match 'func New' internal"
.\gofastsh.exe batch "fd -e go internal | wc -l" "git --version" "go version"

# Warm PowerShell / Git Bash pools
.\gofastsh.exe run --shell gitbash "uname -a"
.\gofastsh.exe run --shell powershell '$PSVersionTable.PSVersion.ToString()'

# Win32 AppContainer kernel sandbox (locked to --root, offline by default; add --sandbox-net for internet)
.\gofastsh.exe run --root C:\path\to\project --sandbox "cmd /c type README.md"
.\gofastsh.exe sandbox-revoke C:\path\to\project

# SSRF-safe web fetch & cached section drilldown
.\gofastsh.exe run "fetch https://raw.githubusercontent.com/yzxz1996/gofastsh/main/README.md"
.\gofastsh.exe run "fetch --section Quickstart https://raw.githubusercontent.com/yzxz1996/gofastsh/main/README.md"
```

### 4. Drop-In Transparent Bash Shim (`fastsh-sh.exe`)

```powershell
# Point Claude Code or any Bash-based runner at fastsh-sh.exe
$env:CLAUDE_CODE_GIT_BASH_PATH = "C:\path\to\gofastsh\fastsh-sh.exe"

# Works identically to bash for -c, -lc, -euo pipefail, scripts, stdin, fd>=3, PIPESTATUS, BASH_SOURCE
.\fastsh-sh.exe -lc 'true | false | true; echo "${PIPESTATUS[*]}"'

# Instant escape hatch to bypass directly to real Git Bash
$env:GOFASTSH_SHIM_PASSTHROUGH = "1"
```

### 5. MCP Server & Local Observability

```powershell
# Preview & wire MCP config safely (Antigravity, Claude Code, Cursor, Codex, OpenCode)
.\gofastsh.exe install --dry-run
.\gofastsh.exe install --only claude-code

# Launch local CSRF-protected observability dashboard (127.0.0.1 only)
.\gofastsh.exe ui
```

---

## Project Structure

```text
cmd/gofastsh/         CLI & 3-tool MCP server entry point
cmd/fastsh-sh/        Transparent POSIX/Bash drop-in shell shim binary
third_party/mvdan-sh/ Vendored mvdan.cc/sh/v3 runtime (PIPESTATUS, BASH_SOURCE, fd>=3, numeric $!, Runner pooling)
internal/types/       Frozen shared interfaces & data contracts
internal/fence/       Canonical symlink/junction-aware --root path fence
internal/winproc/     AV-clean Win32 Job Objects, AppContainer kernel sandbox, Idle-Drain cutoff, CP936/GBK decoder, Warm Shell Pool
internal/cache/       16-way sharded bounded cache + ReadDirectoryChangesW + write-barrier epochs
internal/shell/       POSIX engine, fail-closed Tier-0 built-ins, pooled Runner & parallel RunBatch
internal/shim/        Bash CLI argument parser, AST fail-closed Git Bash fallback & stdio passthrough
internal/digest/      ANSI/progress filter, error-preserving trim + spill, HTML->Markdown & SmartDigest
internal/web/         SSRF-guarded HTTP fetcher + 1-hour LRU/disk cache
internal/metrics/     Local JSONL + O(1) ring-buffer telemetry store (sync/write-only/async modes)
internal/mcp/         3-tool dual-protocol JSON-RPC 2.0 stdio MCP server
internal/doctor/      Live benchmark & stability diagnostics
internal/ui/          127.0.0.1 CSRF-protected observability dashboard
internal/install/     Reversible backup-first MCP config installer
```

---

## License

`gofastsh` is released under the [MIT License](LICENSE). Vendored runtime packages under `third_party/mvdan-sh/` retain their original [BSD-3-Clause License](third_party/mvdan-sh/LICENSE).
