<div align="center">

# gofastsh

**Near-zero-overhead Windows POSIX shell engine, AppContainer sandbox, drop-in `bash` shim & 3-tool MCP server — in pure Go.**

[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![CGO](https://img.shields.io/badge/CGO-0%20(Pure%20Go)-brightgreen)]()
[![Platform](https://img.shields.io/badge/Platform-Windows%2010%2F11%20amd64-0078D6?logo=windows&logoColor=white)]()
[![MCP](https://img.shields.io/badge/MCP-Stdio%20JSON--RPC%202.0-6E56CF)]()
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

**English** | [简体中文](README_CN.md)

*`1.39 µs` in-process Bash · `214,823 QPS` MCP stdio burst · `7.62 ms` cold-start shim (faster than `cmd.exe`) · `3×–23×` faster MCP than Rust `fastsh`*

</div>

---

## Why `gofastsh`?

AI coding agents and developer workflows on Windows pay a brutal tax on every shell call: **20–25 ms** per Git Bash spawn, **170–250 ms** per PowerShell spawn, silent `CP936/GBK` mojibake, orphaned grandchild pipes that hang for 30+ seconds, and antivirus false positives from naive process-suspension wrappers.

`gofastsh` solves all of them in two standalone static Windows binaries (`gofastsh.exe` and `fastsh-sh.exe`) with **real Bash fidelity** and **kernel-level isolation**:

- **Real POSIX/Bash Semantics, Zero Silent Exit-0 Wrong Outputs:** Powered by a vendored & extended [`mvdan.cc/sh/v3`](https://github.com/mvdan/sh) (`LangBash`) runtime with native `PIPESTATUS`, `BASH_SOURCE` call stacks, `fd >= 3` redirections (`exec 3>`, `read -u 3`, `3>&1 1>&2 2>&3`, `{fd}>file`, `<>`), numeric OS `$!` PIDs, virtual POSIX paths (`$PWD`, `$HOME`, `~`, `/tmp`, `[[ ... ]]`), and **fail-closed** Tier-0 built-ins (`rg`, `fd`, `outline`, `slice`, `cat`, `head`, `tail`, `wc`, `diff`, `fetch`).
- **AV-Clean Win32 Job Objects & Orphan Pipe Cutoff:** Spawns external commands atomically into `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE` via `PROC_THREAD_ATTRIBUTE_JOB_LIST` (no `CREATE_SUSPENDED` + `ResumeThread` Process Hollowing pattern), and cleanly detaches orphaned grandchild pipes after `150 ms` of idle silence.
- **Native Win32 AppContainer Kernel Sandbox (`--sandbox`):** Real Windows 10/11 Low Mandatory Level kernel sandboxing (`S-1-16-4096`) with **zero Docker and zero VMs** — filesystem locked to `--root` and offline by default (`--sandbox-net` opts into outbound internet).
- **Drop-In Transparent `bash` Shim (`fastsh-sh.exe`):** Point `CLAUDE_CODE_GIT_BASH_PATH` or any tool's bash path directly at `fastsh-sh.exe`. Standard scripts execute in-process faster than `cmd.exe` cold start; exotic GNU Bash constructs (`<(...)`, `extglob`, `mapfile`, interactive TTYs) fail closed transparently to real Git Bash.

---

## Performance Benchmarks: `gofastsh` (Go) vs [`fastsh`](https://github.com/QwinkleTee/fastsh) v1.4.2 (Rust)

Head-to-head measurements run on the same repository and identical workloads against Rust `fastsh v1.4.2` (compiled with release profile `opt-level = 3`, `lto = "thin"`, `strip = true`) and native Windows shells.

### 1. Live Stdio MCP Server (Identical Handshake & Workloads)

| MCP Workload | `gofastsh` (Go) p50 | `fastsh v1.4.2` (Rust) p50 | `gofastsh` QPS | Rust `fastsh` QPS | Delta |
|---|---:|---:|---:|---:|---|
| `tools/list` (500×) | **`9.8 µs`** | `37.7 µs` | **`47,138`** | `15,248` | **`3.8×` lower p50 · `3.1×` QPS** |
| `tools/call` `echo hi` (1000×) | **`30.7 µs`** | `91.3 µs` | **`22,281`** | `8,455` | **`3.0×` lower p50 · `2.6×` QPS** |
| `tools/call` `cat go.mod` (500×) | **`30.7 µs`** | `327.5 µs` | **`21,683`** | `2,767` | **`10.7×` lower p50 · `7.8×` QPS** |
| `tools/call` `cat go.mod \| wc -l` (500×) | **`66.6 µs`** | `371.1 µs` | **`10,521`** | `2,476` | **`5.6×` lower p50 · `4.2×` QPS** |
| `tools/call` `rg "func New" internal` (200×) | **`170.4 µs`** | `988.8 µs` | **`4,784`** | `959` | **`5.8×` lower p50 · `5.0×` QPS** |
| `tools/call` `fd -e go internal` (200×) | **`40.3 µs`** | `922.1 µs` | **`16,056`** | `1,026` | **`22.9×` lower p50 · `15.6×` QPS** |
| `tools/call` `outline engine.go` (200×) | `743.3 µs` | **`248.4 µs`** | `1,181` | **`3,507`** | Rust `3.0×` faster\* |
| `tools/call` `run_batch` 8 cmds (100×) | **`199.4 µs`** | `870.2 µs` | **`3,610`** | `1,081` | **`4.4×` lower p50 · `3.3×` QPS** |
| **500× Pipelined Concurrent Burst** | **`2.33 ms` total** | `25.43 ms` total | **`214,823`** | `19,660` | **`10.9×` burst throughput** |

> \*`gofastsh`'s `outline` runs Go's full `go/parser` AST for `.go` files (exact receiver/signature parsing), whereas Rust `fastsh` uses line-based regex matching.

### 2. Cold-Start CLI Latency (30 Runs After 5 Warmups)

| Command | `fastsh-sh` (Go Shim) p50 | `gofastsh run` (Go) p50 | `fastsh v1.4.2` (Rust) p50 | Native Baselines |
|---|---:|---:|---:|---|
| `echo hi` | **`7.62 ms`** *(p95 `7.87 ms`)* | `14.14 ms` | `10.31 ms` | `cmd.exe`: `7.94 ms` · Git Bash: `21.86 ms` · PowerShell: `176.3 ms` |
| `cat go.mod` | **`7.88 ms`** *(p95 `8.45 ms`)* | `14.38 ms` | `10.73 ms` | `fastsh-sh` **`1.36×` faster** than Rust `fastsh` |
| `cat go.mod \| wc -l` | **`8.20 ms`** *(p95 `8.76 ms`)* | `14.96 ms` | `11.11 ms` | `fastsh-sh` **`1.35×` faster** than Rust `fastsh` |
| `rg "func New" internal` | **`9.64 ms`** *(p95 `10.46 ms`)* | `16.68 ms` | `19.62 ms` | `fastsh-sh` **`2.04×` faster** (`gofastsh run` `1.18×` faster) |
| `fd -e go internal` | **`8.28 ms`** *(p95 `8.90 ms`)* | `14.73 ms` | `17.04 ms` | `fastsh-sh` **`2.06×` faster** (`gofastsh run` `1.16×` faster) |
| `outline engine.go` | **`9.07 ms`** *(p95 `9.77 ms`)* | `15.67 ms` | `10.58 ms` | `fastsh-sh` **`1.17×` faster** than Rust `fastsh` |

> Note: `fastsh-sh.exe` skips disk telemetry writes for minimal one-shot latency, whereas `gofastsh run` synchronously appends local JSONL telemetry on each CLI invocation.

### 3. Footprint, Protocol Overhead & Build Speed

| Metric | `gofastsh` (Go) | `fastsh v1.4.2` (Rust) | Delta |
|---|---:|---:|---|
| Stripped Release Binary Size | **`10.39 MB`** (`fastsh-sh`: **`9.69 MB`**) | `15.32 MB` | **`32%` smaller binary** |
| MCP `tools/list` Schema Payload | **`1,682 bytes`** (3 tools) | `4,843 bytes` (3 tools) | **`65%` fewer schema tokens** |
| Live MCP Process Memory (RSS) | `25.66 MB` *(peak `26.00 MB`)* | **`19.64 MB`** *(peak `20.70 MB`)* | Rust uses `~6 MB` less RAM |
| Clean Release Build Time | **`6.1 s`** (`go build -a`) | `131.5 s` (`cargo build --release`) | **`21.5×` faster clean build** |

### 4. In-Process Go Microbenchmarks

| Benchmark | Latency | Allocations / Throughput |
|---|---|---|
| `Engine.Run("echo hi")` (1 thread) | **`1.39 µs/op`** | `601 B/op` · `13 allocs/op` |
| `Engine.Run("echo hi")` (16 threads parallel) | **`460 ns/op`** | **`2.17M cmd/s`** |
| `Engine.Run("cat ...")` (warm cache) | **`13.7 µs/op`** | `2,636 B/op` · `30 allocs/op` |
| `mcp.Server.handleRequest` (`tools/call echo`) | **`2.69 µs/op`** | `1,444 B/op` · `29 allocs/op` |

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

### Key Capabilities

1. **Fail-Closed Tier-0 Built-ins:** `rg`, `fd`, `outline`, `slice`, `cat`, `head`, `tail`, `wc`, `diff`, `basename`, `dirname`, `date`, `whoami`, `hostname`, `env`, `printenv`, `fetch` — backed by a 16-way sharded `WorkspaceCache` with Win32 `ReadDirectoryChangesW` invalidation (auto-evicting dead watchers) and synchronous write barriers.
2. **Non-UTF-8 Windows Console Safety:** Zero-copy UTF-8 fast path with automatic Windows ACP/OEM fallback (`CP936`/`GBK`, `GB18030`, `CP950`, `CP932`, `CP949`, `CP1252`).
3. **SSRF-Safe Web Distiller (`fetch`):** Blocks cloud IMDS (`169.254.169.254`), RFC1918, CGNAT, link-local, DNS rebinding, and cross-origin loopback redirects (while supporting TUN Fake-IP `198.18.0.0/15` for validated public hostnames), distilling HTML into `<8.8 KB` line-numbered structural maps with 1-hour local cache (`--section`, `--query`, `--find`, `--lines`).
4. **Error-Preserving Output Filter:** Strips ANSI escapes, collapses progress-bar spam with a zero-alloc fast path, preserves head + error/stacktrace lines + tail when capping huge outputs, and spills full raw logs to disk.
5. **Ultra-Lean 3-Tool MCP Server:** Exposes strictly 3 tools (`run`, `run_batch`, `session`; `1,682 bytes` total schema, zero `anyOf`/`oneOf` bloat), supports concurrent non-blocking `tools/call` + `notifications/cancelled`, optional `--root` canonical path fencing, local `127.0.0.1` observability dashboard (`gofastsh ui`), and reversible `.gofastsh.bak` MCP wiring (`gofastsh install`) with **zero punitive deny hooks**.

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
