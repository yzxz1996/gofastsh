package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"gofastsh/internal/fence"
	"gofastsh/internal/types"
)

const (
	defaultProtocolVersion = "2024-11-05"
	protocolVersion2026    = "2026-07-28"
	serverName             = "gofastsh"
	serverVersion          = "0.1.0"
	serverInstructions     = "Windows-native fast shell runner (run, run_batch, session). Prefer run_batch for parallel read-only checks; use built-ins rg/fd/outline/slice/fetch for sub-5ms cached execution, shell=powershell|gitbash for warm pools, and sandbox=true for Win32 AppContainer isolation."
	discoverTTLMs          = 3600000
	maxLineBytes           = 16 << 20 // 16 MiB max JSON-RPC line size

	metaKeyProtocolVersion = "io.modelcontextprotocol/protocolVersion"
	metaKeyServerInfo      = "io.modelcontextprotocol/serverInfo"
)

var supportedProtocolVersions = map[string]bool{
	"2024-11-05": true,
	"2025-03-26": true,
	"2025-06-18": true,
	"2025-11-25": true,
	"2026-07-28": true,
}

type initializeParams struct {
	ProtocolVersion string `json:"protocolVersion"`
}

type requestMetaEnvelope struct {
	Meta map[string]any `json:"_meta"`
}

type cancelNotificationParams struct {
	RequestID json.RawMessage `json:"requestId"`
}

func negotiateProtocolVersion(raw json.RawMessage) string {
	if len(bytes.TrimSpace(raw)) == 0 {
		return defaultProtocolVersion
	}
	var p initializeParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return defaultProtocolVersion
	}
	v := strings.TrimSpace(p.ProtocolVersion)
	if supportedProtocolVersions[v] {
		return v
	}
	return defaultProtocolVersion
}

var (
	metaKeyNeedle     = []byte(`"_meta"`)
	runToolNameNeedle = []byte(`"run"`)

	jsonBufPool = sync.Pool{
		New: func() any {
			return bytes.NewBuffer(make([]byte, 0, 512))
		},
	}

	staticDiscoverResult         json.RawMessage
	staticToolsList2026Result    json.RawMessage
	staticToolsListClassicResult json.RawMessage
	staticPing2026Result         = json.RawMessage(`{"resultType":"complete"}`)
	staticPingClassicResult      = json.RawMessage(`{}`)
)

func init() {
	defs := defaultToolDefinitions()
	var err error
	staticDiscoverResult, err = json.Marshal(map[string]any{
		"resultType":        "complete",
		"supportedVersions": []string{protocolVersion2026},
		"capabilities": map[string]any{
			"tools": map[string]any{},
		},
		"_meta": map[string]any{
			metaKeyServerInfo: map[string]string{
				"name":    serverName,
				"version": serverVersion,
			},
		},
		"instructions": serverInstructions,
		"ttlMs":        discoverTTLMs,
		"cacheScope":   "public",
	})
	if err != nil {
		panic("mcp: marshal static discover result: " + err.Error())
	}
	staticToolsList2026Result, err = json.Marshal(map[string]any{
		"resultType": "complete",
		"tools":      defs,
		"ttlMs":      discoverTTLMs,
		"cacheScope": "public",
	})
	if err != nil {
		panic("mcp: marshal static 2026 tools list: " + err.Error())
	}
	staticToolsListClassicResult, err = json.Marshal(map[string]any{
		"tools": defs,
	})
	if err != nil {
		panic("mcp: marshal static classic tools list: " + err.Error())
	}
}

func extractMetaProtocolVersion(raw json.RawMessage) string {
	// Zero-alloc fast skip: 99% of MCP requests omit _meta.
	if len(raw) == 0 || !bytes.Contains(raw, metaKeyNeedle) {
		return ""
	}
	var env requestMetaEnvelope
	if err := json.Unmarshal(raw, &env); err != nil || len(env.Meta) == 0 {
		return ""
	}
	if v, ok := env.Meta[metaKeyProtocolVersion].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

var errLineTooLarge = errors.New("json-rpc message exceeds 16 MiB limit")

type inFlightEntry struct {
	cancel context.CancelFunc
}

// Server implements a lean dual-protocol JSON-RPC 2.0 MCP server over stdio,
// supporting both classic MCP (2024-11-05..2025-11-25) and stateless MCP 2026-07-28
// (server/discover, resultType, cache hints, and concurrent pooled requests for OpenCode V2).
type Server struct {
	exec        types.ShellExecutor
	runner      types.ProcessRunner
	defaultRoot string
	fence       *fence.Fence
	fenceErr    error
	writeMu     sync.Mutex

	stateMu  sync.Mutex
	seen2026 atomic.Bool
	inFlight map[string]*inFlightEntry
}

// NewServer constructs an MCP stdio server backed by exec and runner.
func NewServer(exec types.ShellExecutor, runner types.ProcessRunner, defaultRoot string) *Server {
	s := &Server{
		exec:        exec,
		runner:      runner,
		defaultRoot: strings.TrimSpace(defaultRoot),
		inFlight:    make(map[string]*inFlightEntry),
	}
	if s.defaultRoot != "" {
		f, err := fence.New(s.defaultRoot)
		if err != nil {
			s.fenceErr = err
		} else {
			s.fence = f
		}
	}
	return s
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type toolDefinition struct {
	Name        string     `json:"name"`
	Description string     `json:"description"`
	InputSchema toolSchema `json:"inputSchema"`
}

type toolSchema struct {
	Type       string                `json:"type"`
	Properties map[string]propSchema `json:"properties"`
	Required   []string              `json:"required,omitempty"`
}

type propSchema struct {
	Type        string      `json:"type"`
	Description string      `json:"description,omitempty"`
	Enum        []string    `json:"enum,omitempty"`
	Items       *toolSchema `json:"items,omitempty"`
}

type toolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type fastRunToolCallParams struct {
	Name      string  `json:"name"`
	Arguments runArgs `json:"arguments"`
}

type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolCallResult struct {
	ResultType string        `json:"resultType,omitempty"`
	Content    []textContent `json:"content"`
	IsError    bool          `json:"isError,omitempty"`
}

type runArgs struct {
	Command    string `json:"command"`
	Cwd        string `json:"cwd,omitempty"`
	TimeoutMs  int    `json:"timeout_ms,omitempty"`
	Shell      string `json:"shell,omitempty"`
	Fresh      bool   `json:"fresh,omitempty"`
	Sandbox    bool   `json:"sandbox,omitempty"`
	SandboxNet bool   `json:"sandbox_net,omitempty"`
}

type runBatchArgs struct {
	Commands []types.BatchItem `json:"commands"`
	Cwd      string            `json:"cwd,omitempty"`
}

type sessionArgs struct {
	Action string `json:"action"`
	ID     string `json:"id,omitempty"`
}

// ServeStdio serves newline-delimited JSON-RPC 2.0 MCP requests from r to w until EOF or ctx cancellation.
// Long-running tools/call requests run concurrently so OpenCode V2 pooled connections and parallel
// Code Mode invocations never head-of-line block each other.
func (s *Server) ServeStdio(ctx context.Context, r io.Reader, w io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	serveCtx, cancelServe := context.WithCancel(ctx)
	br := bufio.NewReaderSize(r, 64*1024)

	var wg sync.WaitGroup
	var writeErrMu sync.Mutex
	var asyncWriteErr error
	recordWriteErr := func(err error) {
		if err == nil {
			return
		}
		writeErrMu.Lock()
		if asyncWriteErr == nil {
			asyncWriteErr = err
		}
		writeErrMu.Unlock()
		cancelServe()
	}

	cleanEOF := false
	defer func() {
		if !cleanEOF {
			cancelServe()
		}
		wg.Wait()
		cancelServe()
	}()

	for {
		if err := serveCtx.Err(); err != nil {
			writeErrMu.Lock()
			werr := asyncWriteErr
			writeErrMu.Unlock()
			if werr != nil {
				return werr
			}
			return err
		}
		writeErrMu.Lock()
		prevAsyncErr := asyncWriteErr
		writeErrMu.Unlock()
		if prevAsyncErr != nil {
			return prevAsyncErr
		}

		line, err := readLineLimited(br, maxLineBytes)
		if err != nil {
			if errors.Is(err, io.EOF) {
				// Clean EOF: drain all already-accepted requests before returning.
				cleanEOF = true
				wg.Wait()
				writeErrMu.Lock()
				werr := asyncWriteErr
				writeErrMu.Unlock()
				return werr
			}
			if errors.Is(err, errLineTooLarge) {
				if werr := s.writeResponse(w, errorResponse(json.RawMessage("null"), -32600, err.Error())); werr != nil {
					return werr
				}
				continue
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}

		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}

		var req rpcRequest
		if err := json.Unmarshal(trimmed, &req); err != nil {
			if werr := s.writeResponse(w, errorResponse(json.RawMessage("null"), -32700, "parse error: "+err.Error())); werr != nil {
				return werr
			}
			continue
		}

		if req.Method == "notifications/cancelled" {
			s.handleCancelled(req.Params)
			continue
		}

		// Dispatch tools/call concurrently so pooled OpenCode V2 sessions and parallel
		// batches never block fast sibling requests.
		if req.Method == "tools/call" && len(bytes.TrimSpace(req.ID)) > 0 {
			reqCopy := req
			reqKey := canonicalIDKey(reqCopy.ID)
			reqCtx, cancel := context.WithCancel(serveCtx)
			entry := &inFlightEntry{cancel: cancel}
			s.registerInFlight(reqKey, entry)

			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() {
					s.unregisterInFlight(reqKey, entry)
					cancel()
				}()
				resp := s.handleRequest(reqCtx, reqCopy)
				if resp != nil {
					if werr := s.writeResponse(w, resp); werr != nil {
						recordWriteErr(werr)
					}
				}
			}()
			continue
		}

		resp := s.handleRequest(serveCtx, req)
		if resp != nil {
			if werr := s.writeResponse(w, resp); werr != nil {
				return werr
			}
		}
	}
}

func (s *Server) registerInFlight(idKey string, entry *inFlightEntry) {
	if idKey == "" || entry == nil {
		return
	}
	s.stateMu.Lock()
	if s.inFlight == nil {
		s.inFlight = make(map[string]*inFlightEntry)
	}
	s.inFlight[idKey] = entry
	s.stateMu.Unlock()
}

func (s *Server) unregisterInFlight(idKey string, entry *inFlightEntry) {
	if idKey == "" {
		return
	}
	s.stateMu.Lock()
	if s.inFlight[idKey] == entry {
		delete(s.inFlight, idKey)
	}
	s.stateMu.Unlock()
}

func (s *Server) handleCancelled(raw json.RawMessage) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return
	}
	var p cancelNotificationParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return
	}
	key := canonicalIDKey(p.RequestID)
	if key == "" {
		return
	}
	s.stateMu.Lock()
	entry := s.inFlight[key]
	s.stateMu.Unlock()
	if entry != nil && entry.cancel != nil {
		entry.cancel()
	}
}

func canonicalIDKey(raw json.RawMessage) string {
	return string(bytes.TrimSpace(raw))
}

func (s *Server) is2026Mode(metaProto string) bool {
	if metaProto == protocolVersion2026 {
		s.seen2026.Store(true)
		return true
	}
	if metaProto != "" {
		return false
	}
	return s.seen2026.Load()
}

func (s *Server) handleRequest(ctx context.Context, req rpcRequest) *rpcResponse {
	isNotification := len(bytes.TrimSpace(req.ID)) == 0
	metaProto := extractMetaProtocolVersion(req.Params)
	if metaProto != "" && !supportedProtocolVersions[metaProto] {
		if isNotification {
			return nil
		}
		return &rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error: &rpcError{
				Code:    -32022,
				Message: fmt.Sprintf("unsupported protocol version: %s", metaProto),
				Data: map[string]any{
					"supportedVersions": []string{protocolVersion2026, "2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"},
				},
			},
		}
	}

	switch req.Method {
	case "server/discover":
		if isNotification {
			return nil
		}
		s.seen2026.Store(true)
		return okResponse(req.ID, staticDiscoverResult)

	case "initialize":
		if isNotification {
			return nil
		}
		negotiated := negotiateProtocolVersion(req.Params)
		s.seen2026.Store(negotiated == protocolVersion2026)
		return okResponse(req.ID, map[string]any{
			"protocolVersion": negotiated,
			"capabilities": map[string]any{
				"tools": map[string]any{},
			},
			"serverInfo": map[string]string{
				"name":    serverName,
				"version": serverVersion,
			},
			"instructions": serverInstructions,
		})

	case "notifications/initialized", "notifications/cancelled":
		return nil

	case "ping":
		if isNotification {
			return nil
		}
		if s.is2026Mode(metaProto) {
			return okResponse(req.ID, staticPing2026Result)
		}
		return okResponse(req.ID, staticPingClassicResult)

	case "tools/list":
		if isNotification {
			return nil
		}
		if s.is2026Mode(metaProto) {
			return okResponse(req.ID, staticToolsList2026Result)
		}
		return okResponse(req.ID, staticToolsListClassicResult)

	case "tools/call":
		if isNotification {
			return nil
		}
		if len(bytes.TrimSpace(req.Params)) == 0 {
			return errorResponse(req.ID, -32602, "missing params")
		}
		var res toolCallResult
		handledFast := false
		// Single-pass decode fast path for the hot "run" tool (avoids RawMessage copy + 2nd json.Unmarshal).
		// Fall back to standard decoding for null/missing/empty-command arguments so validation errors match verbatim.
		if bytes.Contains(req.Params, runToolNameNeedle) {
			var fp fastRunToolCallParams
			if err := json.Unmarshal(req.Params, &fp); err == nil && fp.Name == "run" && fp.Arguments.Command != "" {
				res = s.callRunParsed(ctx, fp.Arguments)
				handledFast = true
			}
		}
		if !handledFast {
			var params toolCallParams
			if err := json.Unmarshal(req.Params, &params); err != nil {
				return errorResponse(req.ID, -32602, "invalid params: "+err.Error())
			}
			switch params.Name {
			case "run":
				res = s.callRun(ctx, params.Arguments)
			case "run_batch":
				res = s.callRunBatch(ctx, params.Arguments)
			case "session":
				res = s.callSession(params.Arguments)
			default:
				res = toolError(fmt.Sprintf("unknown tool %q", params.Name))
			}
		}
		if s.is2026Mode(metaProto) {
			res.ResultType = "complete"
		}
		return okResponse(req.ID, res)

	default:
		if isNotification || strings.HasPrefix(req.Method, "notifications/") {
			return nil
		}
		return errorResponse(req.ID, -32601, fmt.Sprintf("method not found: %s", req.Method))
	}
}

// toolDefinitions returns strictly 3 ultra-lean tool schemas with zero anyOf/oneOf bloat.
func (s *Server) toolDefinitions() []toolDefinition {
	return defaultToolDefinitions()
}

func defaultToolDefinitions() []toolDefinition {
	return []toolDefinition{
		{
			Name:        "run",
			Description: "Fast Windows shell runner with in-process POSIX builtins (rg/fd/outline/slice/fetch), warm PowerShell/Git Bash pools, GBK decoding, pipe-stall recovery, and optional AppContainer sandbox.",
			InputSchema: toolSchema{
				Type: "object",
				Properties: map[string]propSchema{
					"command":     {Type: "string", Description: "Shell command to run"},
					"cwd":         {Type: "string", Description: "Working directory"},
					"timeout_ms":  {Type: "integer", Description: "Timeout in ms (default 30000)"},
					"shell":       {Type: "string", Description: "Shell backend", Enum: []string{"auto", "posix", "powershell", "gitbash"}},
					"fresh":       {Type: "boolean", Description: "Bypass read cache"},
					"sandbox":     {Type: "boolean", Description: "Win32 AppContainer kernel sandbox (offline by default)"},
					"sandbox_net": {Type: "boolean", Description: "Allow outbound internet inside AppContainer sandbox"},
				},
				Required: []string{"command"},
			},
		},
		{
			Name:        "run_batch",
			Description: "Run multiple shell commands concurrently in a single call.",
			InputSchema: toolSchema{
				Type: "object",
				Properties: map[string]propSchema{
					"commands": {
						Type:        "array",
						Description: "Commands to run in parallel",
						Items: &toolSchema{
							Type: "object",
							Properties: map[string]propSchema{
								"id":         {Type: "string"},
								"command":    {Type: "string"},
								"cwd":        {Type: "string"},
								"timeout_ms": {Type: "integer"},
							},
							Required: []string{"command"},
						},
					},
					"cwd": {Type: "string", Description: "Default working directory"},
				},
				Required: []string{"commands"},
			},
		},
		{
			Name:        "session",
			Description: "List or kill tracked detached children and warm shell workers.",
			InputSchema: toolSchema{
				Type: "object",
				Properties: map[string]propSchema{
					"action": {Type: "string", Description: "list or kill", Enum: []string{"list", "kill"}},
					"id":     {Type: "string", Description: "Session ID for kill"},
				},
				Required: []string{"action"},
			},
		},
	}
}

func (s *Server) checkExecReady() (toolCallResult, bool) {
	if s.exec == nil {
		return toolError("shell executor is not configured"), false
	}
	if s.fenceErr != nil {
		return toolError("invalid server root fence: " + s.fenceErr.Error()), false
	}
	return toolCallResult{}, true
}

func (s *Server) callRun(ctx context.Context, raw json.RawMessage) toolCallResult {
	if errRes, ok := s.checkExecReady(); !ok {
		return errRes
	}

	var args runArgs
	if err := unmarshalArguments(raw, &args); err != nil {
		return toolError("invalid arguments: " + err.Error())
	}
	return s.callRunParsed(ctx, args)
}

func (s *Server) callRunParsed(ctx context.Context, args runArgs) toolCallResult {
	if errRes, ok := s.checkExecReady(); !ok {
		return errRes
	}
	if strings.TrimSpace(args.Command) == "" {
		return toolError("invalid arguments: command is required")
	}
	if args.TimeoutMs < 0 {
		return toolError("invalid arguments: timeout_ms must be >= 0")
	}

	shellKind, err := normalizeShell(args.Shell)
	if err != nil {
		return toolError("invalid arguments: " + err.Error())
	}

	opts := types.RunOptions{
		Cwd:             args.Cwd,
		Root:            s.defaultRoot,
		Fresh:           args.Fresh,
		Sandbox:         args.Sandbox,
		SandboxAllowNet: args.SandboxNet,
		ShellKind:       shellKind,
	}
	if args.TimeoutMs > 0 {
		opts.Timeout = time.Duration(args.TimeoutMs) * time.Millisecond
	}

	if s.fence != nil && s.fence.Enabled() {
		var resolved string
		var err error
		if strings.TrimSpace(args.Cwd) == "" {
			resolved = s.fence.Root()
		} else {
			resolved, err = s.fence.ResolvePath(s.fence.Root(), args.Cwd)
		}
		if err != nil {
			return toolError("invalid cwd: " + err.Error())
		}
		opts.Cwd = resolved
		opts.Root = s.fence.Root()
	}

	res := s.exec.Run(ctx, args.Command, opts)
	return toolCallResult{
		Content: []textContent{{Type: "text", Text: formatRunResult(res)}},
		IsError: res.Error != "",
	}
}

func (s *Server) callRunBatch(ctx context.Context, raw json.RawMessage) toolCallResult {
	if s.exec == nil {
		return toolError("shell executor is not configured")
	}
	if s.fenceErr != nil {
		return toolError("invalid server root fence: " + s.fenceErr.Error())
	}

	var args runBatchArgs
	if err := unmarshalArguments(raw, &args); err != nil {
		return toolError("invalid arguments: " + err.Error())
	}
	if len(args.Commands) == 0 {
		return toolError("invalid arguments: commands array must not be empty")
	}

	baseOpts := types.RunOptions{
		Cwd:  args.Cwd,
		Root: s.defaultRoot,
	}
	if s.fence != nil && s.fence.Enabled() {
		var resolvedBase string
		var err error
		if strings.TrimSpace(args.Cwd) == "" {
			resolvedBase = s.fence.Root()
		} else {
			resolvedBase, err = s.fence.ResolvePath(s.fence.Root(), args.Cwd)
		}
		if err != nil {
			return toolError("invalid cwd: " + err.Error())
		}
		baseOpts.Cwd = resolvedBase
		baseOpts.Root = s.fence.Root()
	}

	items := make([]types.BatchItem, len(args.Commands))
	for i, item := range args.Commands {
		if strings.TrimSpace(item.Command) == "" {
			return toolError(fmt.Sprintf("invalid arguments: commands[%d].command is required", i))
		}
		if item.TimeoutMs < 0 {
			return toolError(fmt.Sprintf("invalid arguments: commands[%d].timeout_ms must be >= 0", i))
		}
		if s.fence != nil && s.fence.Enabled() && strings.TrimSpace(item.Cwd) != "" {
			resolved, err := s.fence.ResolvePath(baseOpts.Cwd, item.Cwd)
			if err != nil {
				return toolError(fmt.Sprintf("invalid commands[%d].cwd: %v", i, err))
			}
			item.Cwd = resolved
		}
		items[i] = item
	}

	batchRes := s.exec.RunBatch(ctx, items, baseOpts)
	return toolCallResult{
		Content: []textContent{{Type: "text", Text: formatBatchResult(items, batchRes)}},
	}
}

func (s *Server) callSession(raw json.RawMessage) toolCallResult {
	if s.runner == nil {
		return toolError("process runner is not configured")
	}

	var args sessionArgs
	if err := unmarshalArguments(raw, &args); err != nil {
		return toolError("invalid arguments: " + err.Error())
	}

	switch strings.ToLower(strings.TrimSpace(args.Action)) {
	case "list":
		sessions := s.runner.ListSessions()
		return toolText(formatSessions(sessions))

	case "kill":
		id := strings.TrimSpace(args.ID)
		if id == "" {
			return toolError("invalid arguments: id is required when action is kill")
		}
		if err := s.runner.KillSession(id); err != nil {
			return toolError(fmt.Sprintf("failed to kill session %q: %v", id, err))
		}
		return toolText(fmt.Sprintf("killed session %s", id))

	default:
		return toolError("invalid arguments: action must be list or kill")
	}
}

func normalizeShell(shell string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(shell)) {
	case "", "auto":
		return "", nil
	case "posix":
		return "posix", nil
	case "powershell":
		return "powershell", nil
	case "gitbash":
		return "gitbash", nil
	default:
		return "", fmt.Errorf("unsupported shell %q (expected auto|posix|powershell|gitbash)", shell)
	}
}

func unmarshalArguments(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return errors.New("arguments object is required")
	}
	return json.Unmarshal(trimmed, dst)
}

func formatRunResult(res types.RunResult) string {
	outTrimmed := strings.TrimRight(res.Stdout, "\r\n")
	errTrimmed := strings.TrimRight(res.Stderr, "\r\n")

	capHint := 64 + len(outTrimmed)
	if len(errTrimmed) > 0 {
		capHint += 16 + len(errTrimmed)
	}
	b := make([]byte, 0, capHint)
	b = append(b, "[exit="...)
	b = strconv.AppendInt(b, int64(res.ExitCode), 10)
	if res.Tier != "" {
		b = append(b, " tier="...)
		b = append(b, res.Tier...)
	}
	b = append(b, " duration="...)
	b = strconv.AppendFloat(b, res.DurationMs, 'f', 1, 64)
	b = append(b, "ms"...)
	if res.CacheHit {
		b = append(b, " cache=hit"...)
	}
	if res.Fallback {
		b = append(b, " fallback=true"...)
	}
	if res.DetachedPipe {
		b = append(b, " detached_pipe=true"...)
		if res.DetachedPID > 0 {
			b = append(b, " detached_pid="...)
			b = strconv.AppendInt(b, int64(res.DetachedPID), 10)
		}
	}
	if res.Truncated {
		b = append(b, " truncated=true"...)
		if res.SpillPath != "" {
			b = append(b, " spill="...)
			b = append(b, res.SpillPath...)
		}
	}
	if res.EncodingFallback != "" {
		b = append(b, " encoding="...)
		b = append(b, res.EncodingFallback...)
	}
	if res.TimedOut {
		b = append(b, " timed_out=true"...)
	}
	if res.Error != "" {
		b = append(b, " error="...)
		b = append(b, res.Error...)
	}
	b = append(b, ']')

	if res.Stdout != "" {
		b = append(b, '\n')
		b = append(b, outTrimmed...)
	}
	if res.Stderr != "" {
		b = append(b, "\n--- stderr ---\n"...)
		b = append(b, errTrimmed...)
	}
	return string(b)
}

func formatBatchResult(items []types.BatchItem, res types.BatchResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[batch total=%d succeeded=%d failed=%d duration=%.1fms]",
		len(res.Results), res.Succeeded, res.Failed, res.DurationMs)

	for i, r := range res.Results {
		label := fmt.Sprintf("#%d", i+1)
		if i < len(items) && items[i].ID != "" {
			label = items[i].ID
		}
		b.WriteString("\n=== ")
		b.WriteString(label)
		if r.Command != "" {
			b.WriteString(": ")
			b.WriteString(r.Command)
		}
		b.WriteString(" ===\n")
		b.WriteString(formatRunResult(r))
	}
	return b.String()
}

func formatSessions(sessions []types.SessionInfo) string {
	if len(sessions) == 0 {
		return "No active sessions."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Sessions (%d):", len(sessions))
	for _, s := range sessions {
		state := "exited"
		if s.Alive {
			state = "alive"
		}
		fmt.Fprintf(&b, "\n- id=%s kind=%s pid=%d state=%s", s.ID, s.Kind, s.PID, state)
		if !s.StartedAt.IsZero() {
			fmt.Fprintf(&b, " started=%s", s.StartedAt.UTC().Format(time.RFC3339))
		}
		if s.Cwd != "" {
			fmt.Fprintf(&b, " cwd=%s", s.Cwd)
		}
		if s.Command != "" {
			fmt.Fprintf(&b, " cmd=%q", s.Command)
		}
	}
	return b.String()
}

func toolText(text string) toolCallResult {
	return toolCallResult{
		Content: []textContent{{Type: "text", Text: text}},
	}
}

func toolError(msg string) toolCallResult {
	return toolCallResult{
		Content: []textContent{{Type: "text", Text: msg}},
		IsError: true,
	}
}

func okResponse(id json.RawMessage, result any) *rpcResponse {
	return &rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	}
}

func errorResponse(id json.RawMessage, code int, msg string) *rpcResponse {
	if len(bytes.TrimSpace(id)) == 0 {
		id = json.RawMessage("null")
	}
	return &rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &rpcError{Code: code, Message: msg},
	}
}

func (s *Server) writeResponse(w io.Writer, resp *rpcResponse) error {
	buf := jsonBufPool.Get().(*bytes.Buffer)
	buf.Reset()

	if resp.Error == nil {
		switch r := resp.Result.(type) {
		case json.RawMessage:
			writeRawResultJSON(buf, resp.ID, r)
		case toolCallResult:
			writeToolCallResultJSON(buf, resp.ID, r)
		default:
			enc := json.NewEncoder(buf)
			enc.SetEscapeHTML(false)
			if err := enc.Encode(resp); err != nil {
				if buf.Cap() <= 64*1024 {
					jsonBufPool.Put(buf)
				}
				return err
			}
		}
	} else {
		enc := json.NewEncoder(buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(resp); err != nil {
			if buf.Cap() <= 64*1024 {
				jsonBufPool.Put(buf)
			}
			return err
		}
	}

	s.writeMu.Lock()
	_, err := w.Write(buf.Bytes())
	s.writeMu.Unlock()
	if buf.Cap() <= 64*1024 {
		jsonBufPool.Put(buf)
	}
	return err
}

func writeCompactID(buf *bytes.Buffer, id json.RawMessage) {
	tid := bytes.TrimSpace(id)
	if len(tid) == 0 {
		buf.WriteString("null")
		return
	}
	if bytes.IndexAny(tid, "\r\n") < 0 {
		buf.Write(tid)
		return
	}
	if err := json.Compact(buf, tid); err != nil {
		buf.WriteString("null")
	}
}

func writeRawResultJSON(buf *bytes.Buffer, id json.RawMessage, raw json.RawMessage) {
	buf.WriteString(`{"jsonrpc":"2.0","id":`)
	writeCompactID(buf, id)
	buf.WriteString(`,"result":`)
	buf.Write(raw)
	buf.WriteString("}\n")
}

func writeToolCallResultJSON(buf *bytes.Buffer, id json.RawMessage, tc toolCallResult) {
	buf.WriteString(`{"jsonrpc":"2.0","id":`)
	writeCompactID(buf, id)
	buf.WriteString(`,"result":{`)
	if tc.ResultType != "" {
		buf.WriteString(`"resultType":`)
		writeJSONString(buf, tc.ResultType)
		buf.WriteByte(',')
	}
	buf.WriteString(`"content":[`)
	for i, c := range tc.Content {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.WriteString(`{"type":`)
		writeJSONString(buf, c.Type)
		buf.WriteString(`,"text":`)
		writeJSONString(buf, c.Text)
		buf.WriteByte('}')
	}
	buf.WriteByte(']')
	if tc.IsError {
		buf.WriteString(`,"isError":true`)
	}
	buf.WriteString("}}\n")
}

const hexDigits = "0123456789abcdef"

// writeJSONString writes an RFC 8259 compliant JSON string literal without HTML escaping
// and without reflection overhead.
func writeJSONString(buf *bytes.Buffer, s string) {
	buf.WriteByte('"')
	start := 0
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if b >= 0x20 && b != '"' && b != '\\' {
				i++
				continue
			}
			if start < i {
				buf.WriteString(s[start:i])
			}
			switch b {
			case '"':
				buf.WriteString(`\"`)
			case '\\':
				buf.WriteString(`\\`)
			case '\b':
				buf.WriteString(`\b`)
			case '\f':
				buf.WriteString(`\f`)
			case '\n':
				buf.WriteString(`\n`)
			case '\r':
				buf.WriteString(`\r`)
			case '\t':
				buf.WriteString(`\t`)
			default:
				buf.WriteString(`\u00`)
				buf.WriteByte(hexDigits[b>>4])
				buf.WriteByte(hexDigits[b&0x0f])
			}
			i++
			start = i
			continue
		}
		c, size := utf8.DecodeRuneInString(s[i:])
		if c == utf8.RuneError && size == 1 {
			if start < i {
				buf.WriteString(s[start:i])
			}
			buf.WriteString(`\ufffd`)
			i += size
			start = i
			continue
		}
		if c == '\u2028' || c == '\u2029' {
			if start < i {
				buf.WriteString(s[start:i])
			}
			buf.WriteString(`\u202`)
			buf.WriteByte(hexDigits[c&0x0f])
			i += size
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		buf.WriteString(s[start:])
	}
	buf.WriteByte('"')
}

// readLineLimited reads a single '\n'-terminated line up to maxBytes using bufio.Reader.
// If a line exceeds maxBytes, the remainder of that line is drained so framing stays synchronized.
func readLineLimited(br *bufio.Reader, maxBytes int) ([]byte, error) {
	// Fast path: 99.9% of JSON-RPC lines fit in a single ReadSlice chunk.
	frag, err := br.ReadSlice('\n')
	if err == nil {
		if len(frag) > maxBytes {
			return nil, errLineTooLarge
		}
		out := make([]byte, len(frag))
		copy(out, frag)
		return out, nil
	}
	if !errors.Is(err, bufio.ErrBufferFull) {
		if errors.Is(err, io.EOF) && len(frag) > 0 {
			if len(frag) > maxBytes {
				return nil, errLineTooLarge
			}
			out := make([]byte, len(frag))
			copy(out, frag)
			return out, nil
		}
		return nil, err
	}

	tooLarge := len(frag) > maxBytes
	var buf []byte
	if !tooLarge {
		buf = make([]byte, len(frag), len(frag)*2)
		copy(buf, frag)
	}

	for {
		frag, err = br.ReadSlice('\n')
		if !tooLarge {
			if len(buf)+len(frag) > maxBytes {
				tooLarge = true
				buf = nil
			} else {
				buf = append(buf, frag...)
			}
		}

		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if tooLarge {
					return nil, errLineTooLarge
				}
				if len(buf) > 0 {
					return buf, nil
				}
			}
			return nil, err
		}
		if tooLarge {
			return nil, errLineTooLarge
		}
		return buf, nil
	}
}
