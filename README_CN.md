<div align="center">

# gofastsh

**纯 Go 打造的近零开销 Windows POSIX Shell 引擎、AppContainer 内核沙箱、透明 `bash` 替代层与三工具 MCP 服务器**

[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![CGO](https://img.shields.io/badge/CGO-0%20(Pure%20Go)-brightgreen)]()
[![Platform](https://img.shields.io/badge/Platform-Windows%2010%2F11%20amd64-0078D6?logo=windows&logoColor=white)]()
[![MCP](https://img.shields.io/badge/MCP-Stdio%20JSON--RPC%202.0-6E56CF)]()
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

[English](README.md) | **简体中文**

*进程内 Bash `1.39 µs` · MCP 并发管道峰值 `214,823 QPS` · 冷启动 `7.62 ms`（快过 `cmd.exe`）· MCP 性能领先 Rust `fastsh` `3×–23×`*

</div>

---

## 为什么做 `gofastsh`？

在 Windows 上运行 AI 编程 Agent 或高频开发脚本，每次命令调用都要支付高昂代价：Git Bash 单次冷启动 **20–25 ms**，PowerShell 冷启动 **170–250 ms**，还常伴随 `CP936/GBK` 控制台乱码、子孙进程占着管道句柄导致的 30 秒以上假死，以及某些进程挂起封装触发杀软的“进程镂空”误报。

`gofastsh` 用两个零依赖静态 Windows 可执行文件（`gofastsh.exe` 与 `fastsh-sh.exe`）一次性解决上述痛点，同时守住 **真实 Bash 语义** 与 **内核级安全隔离**：

- **真实 POSIX / Bash 语义，杜绝“静默 Exit 0 错输出”**：内置定制增强版 [`mvdan.cc/sh/v3`](https://github.com/mvdan/sh)（`LangBash`）AST 解释器，原生支持 `PIPESTATUS`、跨 `source` / 函数的 `BASH_SOURCE` 调用栈、`fd >= 3` 重定向（`exec 3>`、`read -u 3`、`3>&1 1>&2 2>&3`、`{fd}>file`、`<>`）、外部后台进程真实数字 PID `$!`、虚拟 POSIX 路径（`$PWD`、`$HOME`、`~`、`/tmp`、`[[ ... ]]`），并配备**严格 Fail-Closed** 的 Tier-0 内置工具（`rg`、`fd`、`outline`、`slice`、`cat`、`head`、`tail`、`wc`、`diff`、`fetch`）。
- **杀软友好 Win32 Job Object 与孤儿管道截断**：通过 `PROC_THREAD_ATTRIBUTE_JOB_LIST` 在 `CreateProcessW` 阶段原子绑定 `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`（**绝不使用** `CREATE_SUSPENDED` + `ResumeThread`，规避 Process Hollowing 误报）；主进程退出后若后台子孙进程仍占着 stdout/stderr，静默 `150 ms` 自动脱离并纳管到 `session` 列表，彻底消灭 25–60 秒管道卡死。
- **原生 Win32 AppContainer 内核沙箱（`--sandbox`）**：直接利用 Windows 10/11 原生低完整性 AppContainer（`S-1-16-4096`），**无需 Docker、无需虚拟机**——内核层强制禁止越出 `--root` 目录读写，且默认完全断网（按需通过 `--sandbox --sandbox-net` 放行外网）。
- **透明 Drop-in `bash` 替代层（`fastsh-sh.exe`）**：将 `CLAUDE_CODE_GIT_BASH_PATH` 或任意工具的 bash 路径直接指向 `fastsh-sh.exe`。常规脚本冷启动比 `cmd.exe` 更快；遇到 `<(...)` 进程替换、`extglob`、`mapfile` 或交互式 TTY，则通过 AST 预检透明无缝回退给系统原生 Git Bash。

---

## 实测性能对比：`gofastsh`（Go）vs [`fastsh`](https://github.com/QwinkleTee/fastsh) v1.4.2（Rust）

在相同代码仓库与完全一致的命令负载下，与 Rust 版 `fastsh v1.4.2`（`--release` 全优化：`opt-level = 3`、`lto = "thin"`、`strip = true`）及 Windows 原生 Shell 进行同机实测对比。

### 1. 实进程 Stdio MCP 服务器压测（标准握手 & 完全对等负载）

| MCP 负载 | `gofastsh` (Go) p50 | `fastsh v1.4.2` (Rust) p50 | `gofastsh` QPS | Rust `fastsh` QPS | 对比结果 |
|---|---:|---:|---:|---:|---|
| `tools/list`（500×） | **`9.8 µs`** | `37.7 µs` | **`47,138`** | `15,248` | **延迟低 `3.8×` · QPS 高 `3.1×`** |
| `tools/call` `echo hi`（1000×） | **`30.7 µs`** | `91.3 µs` | **`22,281`** | `8,455` | **延迟低 `3.0×` · QPS 高 `2.6×`** |
| `tools/call` `cat go.mod`（500×） | **`30.7 µs`** | `327.5 µs` | **`21,683`** | `2,767` | **延迟低 `10.7×` · QPS 高 `7.8×`** |
| `tools/call` `cat go.mod \| wc -l`（500×） | **`66.6 µs`** | `371.1 µs` | **`10,521`** | `2,476` | **延迟低 `5.6×` · QPS 高 `4.2×`** |
| `tools/call` `rg "func New" internal`（200×） | **`170.4 µs`** | `988.8 µs` | **`4,784`** | `959` | **延迟低 `5.8×` · QPS 高 `5.0×`** |
| `tools/call` `fd -e go internal`（200×） | **`40.3 µs`** | `922.1 µs` | **`16,056`** | `1,026` | **延迟低 `22.9×` · QPS 高 `15.6×`** |
| `tools/call` `outline engine.go`（200×） | `743.3 µs` | **`248.4 µs`** | `1,181` | **`3,507`** | Rust 快 `3.0×`\* |
| `tools/call` `run_batch` 8 命令并发（100×） | **`199.4 µs`** | `870.2 µs` | **`3,610`** | `1,081` | **延迟低 `4.4×` · QPS 高 `3.3×`** |
| **500× 管道并发突发（Pipelined Burst）** | **`2.33 ms` 总计** | `25.43 ms` 总计 | **`214,823`** | `19,660` | **并发吞吐领先 `10.9×`** |

> \*`gofastsh` 的 `outline` 对 `.go` 文件调用标准库 `go/parser` 做完整语法树解析（精确提取方法接收者与签名），而 Rust `fastsh` 采用逐行正则扫描。

### 2. 冷启动 CLI 延迟对比（预热 5 次后连续 30 次）

| 命令 | `fastsh-sh` (Go Shim) p50 | `gofastsh run` (Go) p50 | `fastsh v1.4.2` (Rust) p50 | 原生基线 / 对比 |
|---|---:|---:|---:|---|
| `echo hi` | **`7.62 ms`** *(p95 `7.87 ms`)* | `14.14 ms` | `10.31 ms` | `cmd.exe`: `7.94 ms` · Git Bash: `21.86 ms` · PowerShell: `176.3 ms` |
| `cat go.mod` | **`7.88 ms`** *(p95 `8.45 ms`)* | `14.38 ms` | `10.73 ms` | `fastsh-sh` 比 Rust `fastsh` **快 `1.36×`** |
| `cat go.mod \| wc -l` | **`8.20 ms`** *(p95 `8.76 ms`)* | `14.96 ms` | `11.11 ms` | `fastsh-sh` 比 Rust `fastsh` **快 `1.35×`** |
| `rg "func New" internal` | **`9.64 ms`** *(p95 `10.46 ms`)* | `16.68 ms` | `19.62 ms` | `fastsh-sh` **快 `2.04×`**（`gofastsh run` 亦快 `1.18×`） |
| `fd -e go internal` | **`8.28 ms`** *(p95 `8.90 ms`)* | `14.73 ms` | `17.04 ms` | `fastsh-sh` **快 `2.06×`**（`gofastsh run` 亦快 `1.16×`） |
| `outline engine.go` | **`9.07 ms`** *(p95 `9.77 ms`)* | `15.67 ms` | `10.58 ms` | `fastsh-sh` 比 Rust `fastsh` **快 `1.17×`** |

> 注：`fastsh-sh.exe` 专为透明单次调用跳过本地遥测写盘；`gofastsh run` 默认每次调用同步追加本地 JSONL 遥测记录。

### 3. 体积、协议开销、内存占用与编译速度

| 指标 | `gofastsh` (Go) | `fastsh v1.4.2` (Rust) | 对比结果 |
|---|---:|---:|---|
| Release 裁剪二进制体积 | **`10.39 MB`**（`fastsh-sh`: **`9.69 MB`**） | `15.32 MB` | **体积小 `32%`** |
| MCP `tools/list` Schema 大小 | **`1,682 bytes`**（3 工具） | `4,843 bytes`（3 工具） | **Schema 体积减少 `65%`，省 Token** |
| MCP 常驻进程内存占用（RSS） | `25.66 MB` *(峰值 `26.00 MB`)* | **`19.64 MB`** *(峰值 `20.70 MB`)* | Rust 少占约 `6 MB` 内存 |
| 完整冷编译耗时 | **`6.1 s`**（`go build -a`） | `131.5 s`（`cargo build --release`） | **编译快 `21.5×`** |

### 4. Go 进程内微基准（Microbenchmarks）

| 基准项 | 耗时 | 内存分配 / 吞吐 |
|---|---|---|
| `Engine.Run("echo hi")`（单线程） | **`1.39 µs/op`** | `601 B/op` · `13 allocs/op` |
| `Engine.Run("echo hi")`（16 线程并发） | **`460 ns/op`** | **`217 万 cmd/s`** |
| `Engine.Run("cat ...")`（热缓存命中） | **`13.7 µs/op`** | `2,636 B/op` · `30 allocs/op` |
| `mcp.Server.handleRequest`（`tools/call echo`） | **`2.69 µs/op`** | `1,444 B/op` · `29 allocs/op` |

---

## 核心架构

```mermaid
flowchart LR
    Caller["AI Agent / 命令行 / 编辑器"] --> Entry["gofastsh.exe (CLI & MCP) / fastsh-sh.exe (Shim)"]
    Entry --> Gate{"AST 语法预检 & 安全策略"}
    Gate -- "高阶 GNU Bash 特性且未启用 --root/--sandbox" --> GitBash["透明委派原生 Git Bash"]
    Gate -- "标准 POSIX / Bash" --> Tier0["Tier-0：池化 mvdan/sh + Fail-Closed 内置命令 + WorkspaceCache"]
    Tier0 -- "--shell powershell | gitbash" --> Tier1["Tier-1：常驻热 Shell 进程池"]
    Tier0 -- "外部命令 / 未知参数" --> Tier2["Tier-2：Win32 Job Object + AppContainer 沙箱 + 孤儿管道截断"]
    Tier2 -- "同步写屏障刷新" --> Tier0
    Tier0 --> Filter["ANSI/进度条折叠 + 保错智能截断落盘 + GBK 自动解码"]
```

### 核心能力一览

1. **Fail-Closed Tier-0 内置工具集**：内置 `rg`、`fd`、`outline`、`slice`、`cat`、`head`、`tail`、`wc`、`diff`、`basename`、`dirname`、`date`、`whoami`、`hostname`、`env`、`printenv`、`fetch`，由 16 分片 `WorkspaceCache`（Win32 `ReadDirectoryChangesW` 失效 + 死监听器自动驱逐 + 同步写屏障）加速。
2. **Windows 非 UTF-8 编码安全**：UTF-8 零拷贝快路径 + Windows ACP/OEM 自动兜底解码（`CP936`/`GBK`、`GB18030`、`CP950`、`CP932`、`CP949`、`CP1252`）。
3. **SSRF 安全网页提炼器（`fetch`）**：拦截云元数据 IMDS（`169.254.169.254`）、RFC1918 私网、CGNAT、链路本地地址、DNS Rebinding 与跨源回环重定向（同时兼容代理 TUN Fake-IP `198.18.0.0/15`），将冗长 HTML 蒸馏为 `<8.8 KB` 带行号的结构化目录，支持 1 小时本地缓存按需下钻（`--section`、`--query`、`--find`、`--lines`）。
4. **保错输出过滤器**：零分配快路径剥离 ANSI 转义码并折叠进度条刷屏；超大输出自动保留头部、报错/堆栈行与尾部，并将完整日志落盘供随时查阅。
5. **极简三工具 MCP 服务器**：严格只暴露 3 个工具（`run`、`run_batch`、`session`，Schema 仅 `1,682 bytes`、零 `anyOf`/`oneOf` 膨胀），支持并发非阻塞 `tools/call` 与 `notifications/cancelled`、可选 `--root` 规范路径围栏、本地 `127.0.0.1` 可观测面板（`gofastsh ui`），以及先备份（`.gofastsh.bak`）再写入的无侵入安装器（`gofastsh install`，**绝不注入惩罚性 deny hook**）。

---

## 快速上手

### 1. 编译静态二进制（纯 Go，无需 CGO / MSVC）

```powershell
$env:CGO_ENABLED = "0"
go build -trimpath -ldflags="-s -w" -o gofastsh.exe ./cmd/gofastsh
go build -trimpath -ldflags="-s -w" -o fastsh-sh.exe ./cmd/fastsh-sh
```

### 2. 本机稳定性与性能体检

```powershell
.\gofastsh.exe doctor
```

自动执行 5 项实机检测：50 次微命令 vs 冷启动 PowerShell 基准测试、POSIX 还原度、写屏障缓存一致性、CP936/GBK 解码、孤儿管道脱困恢复，以及 AppContainer 内核沙箱可用性检测。

### 3. 日常命令、并发批处理、网页提炼与内核沙箱

```powershell
# Tier-0 POSIX 与内置代码探索
.\gofastsh.exe run "echo $(( 2 + 3 * 4 ))"
.\gofastsh.exe run "outline --match 'func New' internal"
.\gofastsh.exe batch "fd -e go internal | wc -l" "git --version" "go version"

# 常驻热 PowerShell / Git Bash 池
.\gofastsh.exe run --shell gitbash "uname -a"
.\gofastsh.exe run --shell powershell '$PSVersionTable.PSVersion.ToString()'

# Win32 AppContainer 内核沙箱（默认锁定 --root 且断网；加 --sandbox-net 放行外网）
.\gofastsh.exe run --root C:\path\to\project --sandbox "cmd /c type README.md"
.\gofastsh.exe sandbox-revoke C:\path\to\project

# SSRF 安全网页抓取与缓存分段下钻
.\gofastsh.exe run "fetch https://raw.githubusercontent.com/yzxz1996/gofastsh/main/README_CN.md"
.\gofastsh.exe run "fetch --section 快速上手 https://raw.githubusercontent.com/yzxz1996/gofastsh/main/README_CN.md"
```

### 4. 透明 Bash 替代层（`fastsh-sh.exe`）

```powershell
# 将 Claude Code 或其他依赖 Git Bash 的工具直接指向 fastsh-sh.exe
$env:CLAUDE_CODE_GIT_BASH_PATH = "C:\path\to\gofastsh\fastsh-sh.exe"

# 完整支持 -c、-lc、-euo pipefail、脚本文件、stdin、fd>=3、PIPESTATUS、BASH_SOURCE
.\fastsh-sh.exe -lc 'true | false | true; echo "${PIPESTATUS[*]}"'

# 一键逃生开关：随时切回原生 Git Bash 直通执行
$env:GOFASTSH_SHIM_PASSTHROUGH = "1"
```

### 5. MCP 安装与本地可观测面板

```powershell
# 预览与安全接入 MCP 客户端（Antigravity、Claude Code、Cursor、Codex、OpenCode）
.\gofastsh.exe install --dry-run
.\gofastsh.exe install --only claude-code

# 启动仅监听本机 127.0.0.1（带 CSRF 保护）的可观测面板
.\gofastsh.exe ui
```

---

## 目录结构

```text
cmd/gofastsh/         CLI 与三工具 MCP 服务器入口
cmd/fastsh-sh/        透明 POSIX/Bash 替代层入口
third_party/mvdan-sh/ 定制内嵌 mvdan.cc/sh/v3 运行时（PIPESTATUS、BASH_SOURCE、fd>=3、数字 $!、Runner 池化）
internal/types/       共享核心接口与数据结构契约
internal/fence/       符号链接/联接点感知的 --root 规范路径围栏
internal/winproc/     杀软友好 Win32 Job Object、AppContainer 内核沙箱、孤儿管道截断、CP936/GBK 解码、热 Shell 池
internal/cache/       16 分片有界缓存 + ReadDirectoryChangesW + 写屏障纪元
internal/shell/       POSIX 引擎、Fail-Closed Tier-0 内置命令、池化 Runner 与并发 RunBatch
internal/shim/        Bash CLI 参数解析、AST Fail-Closed 回退与 stdio 直通
internal/digest/      ANSI/进度条折叠、保错智能截断与落盘、HTML->Markdown 与结构化蒸馏
internal/web/         SSRF 防护 HTTP 客户端 + 1 小时 LRU/磁盘缓存
internal/metrics/     本地 JSONL + O(1) 环形缓冲遥测存储（同步 / 只写 / 异步三模式）
internal/mcp/         三工具双协议 JSON-RPC 2.0 stdio MCP 服务器
internal/doctor/      实机基准与稳定性自检
internal/ui/          127.0.0.1 CSRF 保护本地可观测面板
internal/install/     备份优先、可逆的 MCP 配置安装器
```

---

## 开源协议

`gofastsh` 采用 [MIT License](LICENSE) 开源；`third_party/mvdan-sh/` 目录下的内嵌运行时保留其原始 [BSD-3-Clause License](third_party/mvdan-sh/LICENSE)。
