package types

import (
	"context"
	"io"
	"time"
)

// RunOptions controls a single command execution across execution tiers.
type RunOptions struct {
	Cwd         string
	Root        string            // Optional --root fence directory (empty = unrestricted)
	Timeout     time.Duration     // <=0 uses default (30s)
	IdleDrain   time.Duration     // Pipe silence cutoff after parent exits (default 150ms)
	MaxOutput   int               // Byte cap for stdout+stderr before smart trim (0 = default 16384; <0 = unlimited)
	Env         map[string]string // Optional extra environment variables
	FallbackEnc string            // e.g. "gbk", "cp936", "none", "" (auto system code page)
	NoBuiltin   map[string]bool   // Commands forced to bypass Tier-0 built-ins ("*" bypasses all)
	Fresh           bool              // Bypass read cache
	Sandbox         bool              // Win32 AppContainer kernel sandbox (falls back to restricted job/env if unavailable)
	SandboxAllowNet bool              // Allow outbound internet capability inside AppContainer (default false = offline)
	ShellKind       string            // "" (auto), "posix", "powershell", "gitbash"
	ScriptName      string            // Optional $0 script/shell name (defaults to "/usr/bin/bash")
	ScriptFile      string            // Optional backing script file path (populates BASH_SOURCE[0])
	Stdin           io.Reader         `json:"-"` // Optional stdin stream for commands, pipelines, and heredocs
	Stdout          io.Writer         `json:"-"` // Optional live streaming stdout sink (bypasses buffering when set)
	Stderr          io.Writer         `json:"-"` // Optional live streaming stderr sink (bypasses buffering when set)
	OnStartPID      func(int)         `json:"-"` // Optional callback invoked immediately when an external child PID starts
}

// RunResult is the structured result of a command execution.
type RunResult struct {
	Command          string  `json:"command"`
	ExitCode         int     `json:"exit_code"`
	Stdout           string  `json:"stdout"`
	Stderr           string  `json:"stderr"`
	DurationMs       float64 `json:"duration_ms"`
	Tier             string  `json:"tier"` // "tier0_builtin", "tier0_posix", "tier1_warm", "tier2_exec"
	CacheHit         bool    `json:"cache_hit,omitempty"`
	Fallback         bool    `json:"fallback,omitempty"`
	Truncated        bool    `json:"truncated,omitempty"`
	SpillPath        string  `json:"spill_path,omitempty"`
	DetachedPipe     bool    `json:"detached_pipe,omitempty"`
	DetachedPID      int     `json:"detached_pid,omitempty"`
	EncodingFallback string  `json:"encoding_fallback,omitempty"`
	TimedOut         bool    `json:"timed_out,omitempty"`
	Error            string  `json:"error,omitempty"`
}

// BatchItem represents one command in a parallel run_batch request.
type BatchItem struct {
	ID        string `json:"id,omitempty"`
	Command   string `json:"command"`
	Cwd       string `json:"cwd,omitempty"`
	TimeoutMs int    `json:"timeout_ms,omitempty"`
}

// BatchResult holds results for run_batch.
type BatchResult struct {
	Results    []RunResult `json:"results"`
	DurationMs float64     `json:"duration_ms"`
	Succeeded  int         `json:"succeeded"`
	Failed     int         `json:"failed"`
}

// FetchOptions controls SSRF-safe web fetching and distillation.
type FetchOptions struct {
	URL           string
	AllowLoopback bool          // LoopbackOnly for direct fetch; false (Strict) for redirects / search
	Fresh         bool          // Bypass 1-hour cache
	Raw           bool          // Skip HTML->Markdown and smart digest
	MaxChars      int           // Default 8800; <0 means full distilled markdown
	Query         string        // Keyword/regex filter against cached doc
	Section       string        // Heading substring filter
	Find          string        // Substring line search
	Lines         string        // "A-B" 1-based line range
	Timeout       time.Duration // <=0 uses default (20s)
}

// FetchResult holds distilled or raw web content.
type FetchResult struct {
	URL         string  `json:"url"`
	FinalURL    string  `json:"final_url,omitempty"`
	StatusCode  int     `json:"status_code"`
	ContentType string  `json:"content_type,omitempty"`
	RawBytes    int     `json:"raw_bytes"`
	Distilled   string  `json:"distilled"`
	TotalLines  int     `json:"total_lines"`
	CacheHit    bool    `json:"cache_hit"`
	DurationMs  float64 `json:"duration_ms"`
	Truncated   bool    `json:"truncated,omitempty"`
	Error       string  `json:"error,omitempty"`
}

// SessionInfo describes a tracked detached child or warm shell worker.
type SessionInfo struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"` // "detached_child", "warm_powershell", "warm_gitbash"
	PID       int       `json:"pid"`
	Command   string    `json:"command,omitempty"`
	Cwd       string    `json:"cwd,omitempty"`
	StartedAt time.Time `json:"started_at"`
	Alive     bool      `json:"alive"`
}

// MetricsEvent records an honest local telemetry event (zero raw sensitive args).
type MetricsEvent struct {
	Timestamp  time.Time `json:"ts"`
	Verb       string    `json:"verb"`
	Tier       string    `json:"tier"`
	DurationMs float64   `json:"duration_ms"`
	ExitCode   int       `json:"exit_code"`
	CacheHit   bool      `json:"cache_hit"`
	Fallback   bool      `json:"fallback"`
	BytesSaved int       `json:"bytes_saved,omitempty"`
	Detached   bool      `json:"detached,omitempty"`
}

// MetricsSummary aggregates local runtime statistics for honest observability.
type MetricsSummary struct {
	TotalCommands    int            `json:"total_commands"`
	TierCounts       map[string]int `json:"tier_counts"`
	CacheHits        int            `json:"cache_hits"`
	Fallbacks        int            `json:"fallbacks"`
	DetachedStalls   int            `json:"detached_stalls"`
	TotalBytesSaved  int64          `json:"total_bytes_saved"`
	AvgDurationMs    float64        `json:"avg_duration_ms"`
	EstTimeSavedSec  float64        `json:"est_time_saved_sec"`
	RecentEvents     []MetricsEvent `json:"recent_events"`
}

// MetricsRecorder records and summarizes local runtime telemetry.
type MetricsRecorder interface {
	Record(ev MetricsEvent)
	Summary(recentLimit int) MetricsSummary
}

// ProcessRunner is implemented by internal/winproc and consumed by internal/shell & internal/mcp.
type ProcessRunner interface {
	ExecExternal(ctx context.Context, name string, args []string, opts RunOptions) RunResult
	ExecWarmShell(ctx context.Context, shellKind string, script string, opts RunOptions) RunResult
	DecodeBytes(raw []byte, fallbackEnc string) (decoded string, usedEncoding string)
	ListSessions() []SessionInfo
	KillSession(id string) error
	Close() error
}

// WebFetcher is implemented by internal/web and consumed by internal/shell (`fetch` builtin) & CLI.
type WebFetcher interface {
	Fetch(ctx context.Context, opts FetchOptions) FetchResult
}

// OutputFilter is implemented by internal/digest and consumed by internal/shell & internal/mcp.
type OutputFilter interface {
	CleanAndTrim(stdout, stderr string, maxBytes int) (cleanOut, cleanErr string, truncated bool, spillPath string, bytesSaved int)
}

// ShellExecutor is implemented by internal/shell and consumed by internal/mcp, internal/doctor, and cmd/gofastsh.
type ShellExecutor interface {
	Run(ctx context.Context, command string, opts RunOptions) RunResult
	RunBatch(ctx context.Context, items []BatchItem, baseOpts RunOptions) BatchResult
	InvalidateAll()
	Stats() map[string]any
	Close() error
}
