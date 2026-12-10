<div align="center">

# gofastsh

**纯 Go 打造的近零开销 Windows POSIX Shell 引擎、AppContainer 内核沙箱、透明 `bash` 替代层与三工具 MCP 服务器**

[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![CGO](https://img.shields.io/badge/CGO-0%20(Pure%20Go)-brightgreen)]()
[![Platform](https://img.shields.io/badge/Platform-Windows%2010%2F11%20amd64-0078D6?logo=windows&logoColor=white)]()
[![MCP](https://img.shields.io/badge/MCP-Stdio%20JSON--RPC%202.0-6E56CF)]()
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

[English](README.md) | **简体中文**

*进程内 Bash `1.39 µs` · MCP 并发管道峰值 `134,369 QPS` · 冷启动 `7.72 ms`（与 `cmd.exe` 持平）· 零 Docker / 零 C/C++ 工具链*

</div>

---

## 为什么做 `gofastsh`？

在 Windows 上运行 AI 编程 Agent 或高频开发脚本，每次命令调用都要支付高昂代价：Git Bash 单次冷启动 **20–25 ms**，PowerShell 冷启动 **170–250 ms**，还常伴随 `CP936/GBK` 控制台乱码、子孙进程占着管道句柄导致的 30 秒以上假死，以及某些进程挂起封装触发国产杀软的“进程镂空”误报。

`gofastsh` 用两个零依赖静态 Windows 可执行文件（`gofastsh.exe` 与 `fastsh-sh.exe`）一次性解决上述痛点，同时守住 **真实 Bash 语义** 与 **内核级安全隔离**：

- **真实 POSIX / Bash 语义，杜绝“静默 Exit 0 错输出”**：内置定制增强版 [`mvdan.cc/sh/v3`](https://github.com/mvdan/sh)（`LangBash`）AST 解释器，原生支持 `PIPESTATUS`、跨 `source` / 函数的 `BASH_SOURCE` 调用栈、`fd >= 3` 重定向（`exec 3>`、`read -u 3`、`3>&1 1>&2 2>&3`、`{fd}>file`、`<>`）、外部后台进程真实数字 PID `$!`、虚拟 POSIX 路径（`$PWD`、`$HOME`、`~`、`/tmp`、`[[ ... ]]`），并配备**严格 Fail-Closed** 的 Tier-0 内置工具（`rg`、`fd`、`outline`、`slice`、`cat`、`head`、`tail`、`wc`、`diff`、`fetch`）。
- **杀软友好 Win32 Job Object 与孤儿管道截断**：通过 `PROC_THREAD_ATTRIBUTE_JOB_LIST` 在 `CreateProcessW` 阶段原子绑定 `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`（**绝不使用** `CREATE_SUSPENDED` + `ResumeThread`，规避 Process Hollowing 误报）；主进程退出后若后台子孙进程仍占着 stdout/stderr，静默 `150 ms` 自动脱离并纳管到 `session` 列表，彻底消灭 25–60 秒管道卡死。
- **原生 Win32 AppContainer 内核沙箱（`--sandbox`）**：直接利用 Windows 10/11 原生低完整性 AppContainer（`S-1-16-4096`），**无需 Docker、无需虚拟机**——内核层强制禁止越出 `--root` 目录读写，且默认完全断网（按需通过 `--sandbox --sandbox-net` 放行外网）。
- **透明 Drop-in `bash` 替代层（`fastsh-sh.exe`）**：将 `CLAUDE_CODE_GIT_BASH_PATH` 或任意工具的 bash 路径直接指向 `fastsh-sh.exe`。常规脚本以接近 `cmd.exe` 的速度在进程内执行；遇到 `<(...)` 进程替换、`extglob`、`mapfile` 或交互式 TTY，则通过 AST 预检透明无缝回退给系统原生 Git Bash。

---

## 实测性能基准

测试环境：**Windows 11 · AMD Ryzen 7 9700X (8C/16T) · Go 1.26.8 (`CGO_ENABLED=0`)**

### 冷启动延迟对比（`echo hi`，预热后连续 25 次）

| Shell / 运行器 | p50 | p95 | 相对速度 |
|---|---:|---:|---|
| **`fastsh-sh.exe -c 'echo hi'`** | **`7.72 ms`** | **`8.57 ms`** | **与原生 `cmd.exe` 持平 · 比 Git Bash 快 2.71× · 比 PowerShell 快 22.8×** |
| Windows `cmd.exe /d /c echo hi` | `7.71 ms` | `8.42 ms` | Windows 原生 `CreateProcessW` 物理下限 |
| Git Bash (`bash.exe -c 'echo hi'`) | `20.93 ms` | `21.62 ms` | MSYS2 / Cygwin fork 模拟开销 |
| Windows PowerShell (`-NoLogo -NoProfile`) | `176.3 ms` | — | .NET CLR 冷启动基线（`gofastsh doctor` 实测） |

### 进程内引擎 & 真实 Stdio MCP 吞吐

| 测试场景 | 延迟 | 吞吐 / 内存分配 |
|---|---|---|
| 进程内 `Engine.Run("echo hi")`（单线程） | **`1.39 µs/op`** | `601 B/op` · `13 allocs/op` |
| 进程内 `Engine.Run("echo hi")`（16 线程并发） | **`460 ns/op`** | **`217 万 cmd/s`** |
| 进程内 `Engine.Run("cat ...")`（热缓存命中） | **`13.7 µs/op`** | `2,636 B/op` · `30 allocs/op` |
| 进程内 MCP `tools/call`（`echo hi`） | **`2.69 µs/op`** | `1,444 B/op` · `29 allocs/op` |
| 实进程 `gofastsh.exe mcp` `echo hi`（1000× stdio） | **`29.6 µs` p50** | **`25,666 QPS`** |
| 实进程 `gofastsh.exe mcp` 缓存 `cat`（500× stdio） | **`31.0 µs` p50** | **`23,652 QPS`** |
| 实进程 `gofastsh.exe mcp` `tools/list`（500× stdio） | **`12.9 µs` p50** | **`37,983 QPS`** |
| 实进程 `gofastsh.exe mcp` 500× 并发管道突发 | **`3.72 ms` 总计** | **`134,369 QPS`** |

---

## 与 Rust 工具对比：`gofastsh`（Go）vs Rust 版 `fastsh` 等运行器

`gofastsh` 的思路受 Rust 编写的 Windows Agent Shell 加速器（如 [`QwinkleTee/fastsh`](https://github.com/QwinkleTee/fastsh)）启发，但在工程实现上刻意选择 **纯 Go**，重点攻克 **POSIX 语义正确性、Windows 内核/杀软稳定性、零门槛编译与高并发 MCP**。

| 对比维度 | `gofastsh`（纯 Go） | Rust `fastsh` / 常见 Rust Shell 封装 |
|---|---|---|
| **Shell 解析与 Bash 还原度** | 真实 AST 解释器（`mvdan.cc/sh/v3` `LangBash`），原生支持 `PIPESTATUS`、`BASH_SOURCE` 栈、`fd >= 3`、真实 `$!`、`[[ ... ]]`、虚拟 POSIX 路径，并带 **AST Fail-Closed 回退**至 Git Bash | 多为手写/部分语法解析与命令模拟；遇到复杂引号、参数展开、`fd >= 3` 或嵌套管道时容易静默返回 Exit 0 却输出错误结果 |
| **内置命令兜底策略** | **严格 Fail-Closed**：遇到未实现的 flag/模式立即无缝委派给外部真实命令（`rg`、`grep`、`cat`、`diff` 等） | 部分 flag 覆盖不全时可能静默忽略参数或偏离 GNU 行为 |
| **Win32 进程与杀软兼容性** | 在 `CreateProcessW` 内通过 `PROC_THREAD_ATTRIBUTE_JOB_LIST` + `HANDLE_LIST` 原子附加 Job Object——**零** `CREATE_SUSPENDED` / `ResumeThread`（避免火绒等杀软误报进程镂空） | 常见做法是 `CREATE_SUSPENDED` + `AssignProcessToJobObject` + `ResumeThread`（极易触发杀软启发式告警），或缺少完整的 Job 进程树回收 |
| **孤儿管道防卡死** | 内置 **150 ms 静默脱离（Idle-Drain Cutoff）**，并将后台 Job Object 纳入 `session` 统一追踪与查杀 | 后台子孙进程继承 stdout/stderr 句柄时，往往会一直阻塞到整条命令超时 |
| **内核级沙箱** | 原生 Windows 10/11 **AppContainer**（`--sandbox` / `--sandbox-net`），默认断网、零 Docker、零虚拟机 | 通常仅做路径前缀校验，或依赖外部容器/第三方沙箱 |
| **缓存一致性** | 16 分片有界缓存 + Win32 `ReadDirectoryChangesW`（死监听器自动驱逐）+ 同步写屏障（Write Barrier）+ `os.Stat` 校验 | 简单 TTL/mtime 缓存或缺少跨命令写屏障，外部写文件后容易读到陈旧内容 |
| **构建与分发体验** | `CGO_ENABLED=0 go build` 仅需 **1–2 秒**，不依赖 MSVC / C++ 工具链 | 需安装 MSVC Build Tools 与 LLVM 链接器，首次 `--release` 编译常需数分钟 |
| **MCP 并发模型** | 原生 Goroutine + 池化 `*interp.Runner` + O(1) 环形缓冲异步遥测（`134K QPS` 管道并发，无异步运行时割裂） | `tokio` 异步生态与同步 Win32 FFI 混用（`spawn_blocking`）带来额外桥接复杂度 |
| **Rust 依然占优的场景** | Go 静态二进制包含运行时（单 exe 约 `10 MB`）且存在 GC | Rust 剥离后体积更小（约 `2–4 MB`），在数 GB 级大文件流式处理上具备零 GC 确定性延迟（如原生 `ripgrep`/`fd`，`gofastsh` 也支持按需直接调用它们） |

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

1. **Fail-Closed Tier-0 内置工具集**：内置 `rg`、`fd`、`outline`、`slice`、`cat`、`head`、`tail`、`wc`、`diff`、`basename`、`dirname`、`date`、`whoami`、`hostname`、`env`、`printenv`、`fetch`，由 16 分片写屏障缓存加速。
2. **Windows 非 UTF-8 编码安全**：UTF-8 零拷贝快路径 + Windows ACP/OEM 自动兜底解码（`CP936`/`GBK`、`GB18030`、`CP950`、`CP932`、`CP949`、`CP1252`）。
3. **SSRF 安全网页提炼器（`fetch`）**：拦截云元数据 IMDS（`169.254.169.254`）、RFC1918 私网、CGNAT、链路本地地址、DNS Rebinding 与跨源回环重定向（同时兼容代理 TUN Fake-IP `198.18.0.0/15`），将冗长 HTML 蒸馏为 `<8.8 KB` 带行号的结构化目录，支持 1 小时本地缓存按需下钻（`--section`、`--query`、`--find`、`--lines`）。
4. **保错输出过滤器**：零分配快路径剥离 ANSI 转义码并折叠进度条刷屏；超大输出自动保留头部、报错/堆栈行与尾部，并将完整日志落盘供随时查阅。
5. **极简三工具 MCP 服务器**：严格只暴露 3 个工具（`run`、`run_batch`、`session`，Schema 仅约 1.5 KB、零 `anyOf`/`oneOf` 膨胀），支持并发非阻塞 `tools/call` 与 `notifications/cancelled`、可选 `--root` 规范路径围栏、本地 `127.0.0.1` 可观测面板（`gofastsh ui`），以及先备份（`.gofastsh.bak`）再写入的无侵入安装器（`gofastsh install`，**绝不注入惩罚性 deny hook**）。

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
