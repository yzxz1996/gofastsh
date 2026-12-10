package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"gofastsh/internal/types"
)

type mockExecutor struct {
	mu          sync.Mutex
	lastCommand string
	lastOpts    types.RunOptions
	runFn       func(ctx context.Context, command string, opts types.RunOptions) types.RunResult
	batchFn     func(ctx context.Context, items []types.BatchItem, baseOpts types.RunOptions) types.BatchResult
}

func (m *mockExecutor) Run(ctx context.Context, command string, opts types.RunOptions) types.RunResult {
	m.mu.Lock()
	m.lastCommand = command
	m.lastOpts = opts
	fn := m.runFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, command, opts)
	}
	return types.RunResult{
		Command:    command,
		ExitCode:   0,
		Stdout:     "ok\n",
		DurationMs: 1.5,
		Tier:       "tier0_builtin",
	}
}

func (m *mockExecutor) RunBatch(ctx context.Context, items []types.BatchItem, baseOpts types.RunOptions) types.BatchResult {
	if m.batchFn != nil {
		return m.batchFn(ctx, items, baseOpts)
	}
	res := make([]types.RunResult, len(items))
	succeeded, failed := 0, 0
	for i, it := range items {
		r := m.Run(ctx, it.Command, baseOpts)
		res[i] = r
		if r.ExitCode == 0 && r.Error == "" {
			succeeded++
		} else {
			failed++
		}
	}
	return types.BatchResult{
		Results:    res,
		DurationMs: 2.3,
		Succeeded:  succeeded,
		Failed:     failed,
	}
}

func (m *mockExecutor) InvalidateAll()        {}
func (m *mockExecutor) Stats() map[string]any { return map[string]any{} }
func (m *mockExecutor) Close() error          { return nil }

type mockRunner struct {
	mu       sync.Mutex
	sessions []types.SessionInfo
	killed   []string
}

func (m *mockRunner) ExecExternal(ctx context.Context, name string, args []string, opts types.RunOptions) types.RunResult {
	return types.RunResult{}
}

func (m *mockRunner) ExecWarmShell(ctx context.Context, shellKind string, script string, opts types.RunOptions) types.RunResult {
	return types.RunResult{}
}

func (m *mockRunner) DecodeBytes(raw []byte, fallbackEnc string) (string, string) {
	return string(raw), "utf-8"
}

func (m *mockRunner) ListSessions() []types.SessionInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]types.SessionInfo, len(m.sessions))
	copy(cp, m.sessions)
	return cp
}

func (m *mockRunner) KillSession(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, s := range m.sessions {
		if s.ID == id {
			m.killed = append(m.killed, id)
			m.sessions = append(m.sessions[:i], m.sessions[i+1:]...)
			return nil
		}
	}
	return fmt.Errorf("session %q not found", id)
}

func (m *mockRunner) Close() error { return nil }

type rpcEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

func sendRPC(t *testing.T, w io.Writer, rd *bufio.Reader, req map[string]any) rpcEnvelope {
	t.Helper()
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	if _, err := w.Write(append(b, '\n')); err != nil {
		t.Fatalf("write request: %v", err)
	}
	line, err := rd.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	var env rpcEnvelope
	if err := json.Unmarshal(line, &env); err != nil {
		t.Fatalf("unmarshal response %q: %v", string(line), err)
	}
	return env
}

func TestServeStdioRoundTrip(t *testing.T) {
	exec := &mockExecutor{
		runFn: func(ctx context.Context, command string, opts types.RunOptions) types.RunResult {
			switch command {
			case "echo hello":
				return types.RunResult{
					Command:      command,
					ExitCode:     0,
					Stdout:       "hello\n",
					DurationMs:   0.8,
					Tier:         "tier0_builtin",
					CacheHit:     true,
					DetachedPipe: true,
					DetachedPID:  4242,
				}
			case "false":
				return types.RunResult{
					Command:    command,
					ExitCode:   1,
					Stderr:     "command returned 1\n",
					DurationMs: 1.1,
					Tier:       "tier0_posix",
				}
			case "boom":
				return types.RunResult{
					Command:    command,
					ExitCode:   -1,
					DurationMs: 0.4,
					Tier:       "tier2_exec",
					Error:      "spawn failed: binary missing",
				}
			default:
				return types.RunResult{
					Command:    command,
					ExitCode:   0,
					Stdout:     "ran:" + command + "\n",
					DurationMs: 1.0,
					Tier:       "tier0_posix",
				}
			}
		},
	}

	runner := &mockRunner{
		sessions: []types.SessionInfo{
			{
				ID:        "sess-1",
				Kind:      "detached_child",
				PID:       4242,
				Command:   "sleep 60",
				Cwd:       `D:\work`,
				StartedAt: time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC),
				Alive:     true,
			},
		},
	}

	srv := NewServer(exec, runner, "")

	clientToServerR, clientToServerW := io.Pipe()
	serverToClientR, serverToClientW := io.Pipe()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- srv.ServeStdio(ctx, clientToServerR, serverToClientW)
		_ = serverToClientW.Close()
	}()

	rd := bufio.NewReader(serverToClientR)

	// 1. initialize
	initResp := sendRPC(t, clientToServerW, rd, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"protocolVersion": "2024-11-05"},
	})
	if initResp.Error != nil {
		t.Fatalf("initialize error: %+v", initResp.Error)
	}
	var initResult struct {
		ProtocolVersion string                 `json:"protocolVersion"`
		Capabilities    map[string]any         `json:"capabilities"`
		ServerInfo      map[string]string      `json:"serverInfo"`
	}
	if err := json.Unmarshal(initResp.Result, &initResult); err != nil {
		t.Fatalf("unmarshal initResult: %v", err)
	}
	if initResult.ProtocolVersion != "2024-11-05" {
		t.Fatalf("unexpected protocolVersion: %q", initResult.ProtocolVersion)
	}
	if initResult.ServerInfo["name"] != "gofastsh" || initResult.ServerInfo["version"] != "0.1.0" {
		t.Fatalf("unexpected serverInfo: %+v", initResult.ServerInfo)
	}
	if _, ok := initResult.Capabilities["tools"]; !ok {
		t.Fatalf("missing tools capability: %+v", initResult.Capabilities)
	}

	// 2. notifications/initialized (must produce NO response; verify by immediately sending ping!)
	if _, err := clientToServerW.Write([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n")); err != nil {
		t.Fatalf("write notification: %v", err)
	}

	// 3. ping
	pingResp := sendRPC(t, clientToServerW, rd, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "ping",
	})
	if pingResp.Error != nil || string(pingResp.ID) != "2" {
		t.Fatalf("unexpected ping response: %+v", pingResp)
	}
	if strings.TrimSpace(string(pingResp.Result)) != "{}" {
		t.Fatalf("expected empty object from ping, got %s", string(pingResp.Result))
	}

	// 4. tools/list: strictly 3 tools & compact schema < 2500 chars & zero anyOf/oneOf
	listResp := sendRPC(t, clientToServerW, rd, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/list",
	})
	if listResp.Error != nil {
		t.Fatalf("tools/list error: %+v", listResp.Error)
	}
	schemaText := string(listResp.Result)
	if len(schemaText) >= 2500 {
		t.Fatalf("tools/list schema too large: %d chars (must be < 2500)", len(schemaText))
	}
	if strings.Contains(schemaText, "anyOf") || strings.Contains(schemaText, "oneOf") {
		t.Fatalf("tools/list schema contains prohibited anyOf/oneOf bloat: %s", schemaText)
	}
	var listResult struct {
		Tools []toolDefinition `json:"tools"`
	}
	if err := json.Unmarshal(listResp.Result, &listResult); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	if len(listResult.Tools) != 3 {
		t.Fatalf("expected strictly 3 tools, got %d", len(listResult.Tools))
	}
	wantNames := []string{"run", "run_batch", "session"}
	for i, want := range wantNames {
		if listResult.Tools[i].Name != want {
			t.Fatalf("tool[%d] = %q, want %q", i, listResult.Tools[i].Name, want)
		}
	}

	// 5a. tools/call run (success + metadata)
	runResp := sendRPC(t, clientToServerW, rd, map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "run",
			"arguments": map[string]any{
				"command":    "echo hello",
				"cwd":        `D:\work`,
				"timeout_ms": 5000,
				"shell":      "auto",
				"fresh":      true,
				"sandbox":    true,
			},
		},
	})
	var runCall toolCallResult
	if err := json.Unmarshal(runResp.Result, &runCall); err != nil {
		t.Fatalf("unmarshal run result: %v", err)
	}
	if runCall.IsError {
		t.Fatalf("expected isError=false, got true: %+v", runCall)
	}
	text := runCall.Content[0].Text
	for _, needle := range []string{"exit=0", "tier=tier0_builtin", "cache=hit", "detached_pipe=true", "detached_pid=4242", "hello"} {
		if !strings.Contains(text, needle) {
			t.Errorf("run output missing %q: %s", needle, text)
		}
	}
	if exec.lastOpts.Timeout != 5*time.Second || !exec.lastOpts.Fresh || !exec.lastOpts.Sandbox || exec.lastOpts.ShellKind != "" {
		t.Errorf("unexpected opts forwarded to exec.Run: %+v", exec.lastOpts)
	}

	// 5b. tools/call run with non-zero exit code -> isError MUST remain false
	failResp := sendRPC(t, clientToServerW, rd, map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "run",
			"arguments": map[string]any{"command": "false"},
		},
	})
	var failCall toolCallResult
	if err := json.Unmarshal(failResp.Result, &failCall); err != nil {
		t.Fatalf("unmarshal fail result: %v", err)
	}
	if failCall.IsError {
		t.Fatalf("non-zero exit code should not set isError=true: %+v", failCall)
	}
	if !strings.Contains(failCall.Content[0].Text, "exit=1") || !strings.Contains(failCall.Content[0].Text, "command returned 1") {
		t.Fatalf("unexpected non-zero output: %s", failCall.Content[0].Text)
	}

	// 5c. tools/call run with hard harness error -> isError MUST be true
	boomResp := sendRPC(t, clientToServerW, rd, map[string]any{
		"jsonrpc": "2.0",
		"id":      6,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "run",
			"arguments": map[string]any{"command": "boom"},
		},
	})
	var boomCall toolCallResult
	if err := json.Unmarshal(boomResp.Result, &boomCall); err != nil {
		t.Fatalf("unmarshal boom result: %v", err)
	}
	if !boomCall.IsError {
		t.Fatalf("hard harness error must set isError=true: %+v", boomCall)
	}

	// 6. tools/call run_batch
	batchResp := sendRPC(t, clientToServerW, rd, map[string]any{
		"jsonrpc": "2.0",
		"id":      7,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "run_batch",
			"arguments": map[string]any{
				"cwd": `D:\work`,
				"commands": []map[string]any{
					{"id": "a", "command": "echo hello"},
					{"id": "b", "command": "false"},
				},
			},
		},
	})
	var batchCall toolCallResult
	if err := json.Unmarshal(batchResp.Result, &batchCall); err != nil {
		t.Fatalf("unmarshal batch result: %v", err)
	}
	if batchCall.IsError {
		t.Fatalf("unexpected batch isError=true: %+v", batchCall)
	}
	batchText := batchCall.Content[0].Text
	for _, needle := range []string{"[batch total=2 succeeded=1 failed=1", "=== a:", "=== b:", "hello", "exit=1"} {
		if !strings.Contains(batchText, needle) {
			t.Errorf("batch text missing %q:\n%s", needle, batchText)
		}
	}

	// 7. tools/call session list & kill
	sessListResp := sendRPC(t, clientToServerW, rd, map[string]any{
		"jsonrpc": "2.0",
		"id":      8,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "session",
			"arguments": map[string]any{"action": "list"},
		},
	})
	var sessListCall toolCallResult
	if err := json.Unmarshal(sessListResp.Result, &sessListCall); err != nil {
		t.Fatalf("unmarshal session list: %v", err)
	}
	if sessListCall.IsError || !strings.Contains(sessListCall.Content[0].Text, "sess-1") {
		t.Fatalf("unexpected session list: %+v", sessListCall)
	}

	sessKillResp := sendRPC(t, clientToServerW, rd, map[string]any{
		"jsonrpc": "2.0",
		"id":      9,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "session",
			"arguments": map[string]any{"action": "kill", "id": "sess-1"},
		},
	})
	var sessKillCall toolCallResult
	if err := json.Unmarshal(sessKillResp.Result, &sessKillCall); err != nil {
		t.Fatalf("unmarshal session kill: %v", err)
	}
	if sessKillCall.IsError || !strings.Contains(sessKillCall.Content[0].Text, "killed session sess-1") {
		t.Fatalf("unexpected session kill: %+v", sessKillCall)
	}

	// Kill missing session -> isError=true
	sessKillMissing := sendRPC(t, clientToServerW, rd, map[string]any{
		"jsonrpc": "2.0",
		"id":      10,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "session",
			"arguments": map[string]any{"action": "kill", "id": "sess-1"},
		},
	})
	var sessMissingCall toolCallResult
	if err := json.Unmarshal(sessKillMissing.Result, &sessMissingCall); err != nil {
		t.Fatalf("unmarshal missing kill: %v", err)
	}
	if !sessMissingCall.IsError {
		t.Fatalf("expected isError=true for missing session kill")
	}

	_ = clientToServerW.Close()
	if err := <-done; err != nil {
		t.Fatalf("ServeStdio returned error: %v", err)
	}
}

func TestServeStdioLargeLineAndFence(t *testing.T) {
	root := t.TempDir()
	exec := &mockExecutor{}
	runner := &mockRunner{}
	srv := NewServer(exec, runner, root)

	// Payload > 128 KB (larger than bufio.Scanner's 64 KB default limit).
	bigCmd := "echo " + strings.Repeat("x", 128*1024)
	req1, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      "big",
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "run",
			"arguments": map[string]any{"command": bigCmd},
		},
	})

	// Escape root fence attempt.
	outside := filepath.Dir(root)
	req2, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      "escape",
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "run",
			"arguments": map[string]any{"command": "pwd", "cwd": outside},
		},
	})

	var in bytes.Buffer
	in.Write(req1)
	in.WriteByte('\n')
	in.Write(req2)
	in.WriteByte('\n')

	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), &in, &out); err != nil {
		t.Fatalf("ServeStdio failed: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 responses, got %d: %s", len(lines), out.String())
	}

	byID := make(map[string]rpcEnvelope, 2)
	for _, ln := range lines {
		var env rpcEnvelope
		if err := json.Unmarshal([]byte(ln), &env); err != nil {
			t.Fatalf("unmarshal response %q: %v", ln, err)
		}
		byID[string(bytes.TrimSpace(env.ID))] = env
	}
	env1, ok1 := byID[`"big"`]
	env2, ok2 := byID[`"escape"`]
	if !ok1 || !ok2 {
		t.Fatalf("missing expected response IDs in %v", byID)
	}
	var call1 toolCallResult
	if err := json.Unmarshal(env1.Result, &call1); err != nil {
		t.Fatalf("unmarshal call1: %v", err)
	}
	if call1.IsError {
		t.Fatalf("large line request failed unexpectedly: %+v", call1)
	}

	var call2 toolCallResult
	if err := json.Unmarshal(env2.Result, &call2); err != nil {
		t.Fatalf("unmarshal call2: %v", err)
	}
	if !call2.IsError || !strings.Contains(call2.Content[0].Text, "escapes --root fence") {
		t.Fatalf("expected fence rejection error, got: %+v", call2)
	}
}

func TestReadLineLimitedOverflow(t *testing.T) {
	input := strings.Repeat("a", 64) + "\nshort\n"
	br := bufio.NewReader(strings.NewReader(input))

	_, err := readLineLimited(br, 32)
	if !errors.Is(err, errLineTooLarge) {
		t.Fatalf("expected errLineTooLarge, got %v", err)
	}
	line, err := readLineLimited(br, 32)
	if err != nil {
		t.Fatalf("expected second line to recover cleanly, got %v", err)
	}
	if string(line) != "short\n" {
		t.Fatalf("expected %q, got %q", "short\n", string(line))
	}
}

func TestInitializeProtocolVersionNegotiation(t *testing.T) {
	srv := NewServer(&mockExecutor{}, &mockRunner{}, "")

	cases := []struct {
		name      string
		params    string
		wantProto string
	}{
		{"legacy 2024-11-05", `{"protocolVersion":"2024-11-05"}`, "2024-11-05"},
		{"2025-03-26", `{"protocolVersion":"2025-03-26"}`, "2025-03-26"},
		{"2025-06-18", `{"protocolVersion":"2025-06-18"}`, "2025-06-18"},
		{"2025-11-25", `{"protocolVersion":"2025-11-25"}`, "2025-11-25"},
		{"unknown falls back", `{"protocolVersion":"2099-01-01"}`, "2024-11-05"},
		{"empty falls back", ``, "2024-11-05"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := rpcRequest{
				JSONRPC: "2.0",
				ID:      json.RawMessage("1"),
				Method:  "initialize",
			}
			if tc.params != "" {
				req.Params = json.RawMessage(tc.params)
			}
			resp := srv.handleRequest(context.Background(), req)
			if resp == nil || resp.Error != nil {
				t.Fatalf("unexpected response: %+v", resp)
			}
			resMap, ok := resp.Result.(map[string]any)
			if !ok {
				t.Fatalf("result not map: %T", resp.Result)
			}
			if got := resMap["protocolVersion"]; got != tc.wantProto {
				t.Fatalf("protocolVersion = %v, want %q", got, tc.wantProto)
			}
		})
	}
}

func TestMCP2026StatelessDiscoverToolsAndCall(t *testing.T) {
	srv := NewServer(&mockExecutor{}, &mockRunner{}, "")

	clientToServerR, clientToServerW := io.Pipe()
	serverToClientR, serverToClientW := io.Pipe()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- srv.ServeStdio(ctx, clientToServerR, serverToClientW)
		_ = serverToClientW.Close()
	}()

	rd := bufio.NewReader(serverToClientR)
	meta2026 := map[string]any{
		metaKeyProtocolVersion: protocolVersion2026,
		"io.modelcontextprotocol/clientInfo": map[string]string{
			"name":    "opencode",
			"version": "2.0.0",
		},
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
	}

	// 1. Stateless server/discover with NO initialize handshake (OpenCode V2 default probe).
	discResp := sendRPC(t, clientToServerW, rd, map[string]any{
		"jsonrpc": "2.0",
		"id":      "discover-1",
		"method":  "server/discover",
		"params":  map[string]any{"_meta": meta2026},
	})
	if discResp.Error != nil {
		t.Fatalf("server/discover error: %+v", discResp.Error)
	}
	var disc map[string]any
	if err := json.Unmarshal(discResp.Result, &disc); err != nil {
		t.Fatalf("unmarshal discover: %v", err)
	}
	if disc["resultType"] != "complete" {
		t.Fatalf("discover resultType=%v, want complete", disc["resultType"])
	}
	if disc["cacheScope"] != "public" || disc["ttlMs"] != float64(discoverTTLMs) {
		t.Fatalf("discover cache hints=%v/%v", disc["ttlMs"], disc["cacheScope"])
	}
	sv := disc["supportedVersions"].([]any)
	if len(sv) == 0 || sv[0] != protocolVersion2026 {
		t.Fatalf("discover supportedVersions=%v, want [%s]", sv, protocolVersion2026)
	}
	metaObj := disc["_meta"].(map[string]any)
	si := metaObj[metaKeyServerInfo].(map[string]any)
	if si["name"] != serverName || si["version"] != serverVersion {
		t.Fatalf("discover serverInfo=%v", si)
	}
	if instr, ok := disc["instructions"].(string); !ok || !strings.Contains(instr, "run_batch") {
		t.Fatalf("discover instructions missing: %v", disc["instructions"])
	}

	// 2. tools/list under 2026-07-28 includes resultType + cache hints + compact 3 tools.
	listResp := sendRPC(t, clientToServerW, rd, map[string]any{
		"jsonrpc": "2.0",
		"id":      "list-1",
		"method":  "tools/list",
		"params":  map[string]any{"_meta": meta2026},
	})
	if listResp.Error != nil {
		t.Fatalf("2026 tools/list error: %+v", listResp.Error)
	}
	var listMap map[string]any
	if err := json.Unmarshal(listResp.Result, &listMap); err != nil {
		t.Fatalf("unmarshal 2026 tools/list: %v", err)
	}
	if listMap["resultType"] != "complete" || listMap["cacheScope"] != "public" || listMap["ttlMs"] != float64(discoverTTLMs) {
		t.Fatalf("2026 tools/list missing required metadata: %+v", listMap)
	}
	if len(listMap["tools"].([]any)) != 3 {
		t.Fatalf("expected 3 tools, got %d", len(listMap["tools"].([]any)))
	}

	// 3. tools/call with OpenCode V2 _meta["ai.opencode/sessionID"] returns resultType="complete".
	callMeta := map[string]any{
		metaKeyProtocolVersion:  protocolVersion2026,
		"ai.opencode/sessionID": "ses_v2_test_123",
	}
	callResp := sendRPC(t, clientToServerW, rd, map[string]any{
		"jsonrpc": "2.0",
		"id":      "call-1",
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "run",
			"arguments": map[string]any{"command": "echo hi"},
			"_meta":     callMeta,
		},
	})
	if callResp.Error != nil {
		t.Fatalf("2026 tools/call error: %+v", callResp.Error)
	}
	var callRes toolCallResult
	if err := json.Unmarshal(callResp.Result, &callRes); err != nil {
		t.Fatalf("unmarshal 2026 callRes: %v", err)
	}
	if callRes.ResultType != "complete" || callRes.IsError {
		t.Fatalf("unexpected 2026 callRes: %+v", callRes)
	}

	// 4. ping in 2026-07-28 mode returns resultType="complete".
	pingResp := sendRPC(t, clientToServerW, rd, map[string]any{
		"jsonrpc": "2.0",
		"id":      "ping-1",
		"method":  "ping",
		"params":  map[string]any{"_meta": meta2026},
	})
	var pingMap map[string]any
	if err := json.Unmarshal(pingResp.Result, &pingMap); err != nil || pingMap["resultType"] != "complete" {
		t.Fatalf("unexpected 2026 ping response: %s", string(pingResp.Result))
	}

	// 5. Unsupported _meta protocolVersion returns -32022 with supportedVersions.
	badVerResp := sendRPC(t, clientToServerW, rd, map[string]any{
		"jsonrpc": "2.0",
		"id":      "bad-ver",
		"method":  "tools/list",
		"params": map[string]any{
			"_meta": map[string]any{
				metaKeyProtocolVersion: "2099-01-01",
			},
		},
	})
	if badVerResp.Error == nil || badVerResp.Error.Code != -32022 {
		t.Fatalf("expected -32022 UnsupportedProtocolVersionError, got %+v", badVerResp.Error)
	}

	_ = clientToServerW.Close()
	if err := <-done; err != nil {
		t.Fatalf("ServeStdio returned error: %v", err)
	}
}

func TestServeStdioConcurrentPoolAndCancel(t *testing.T) {
	slowStarted := make(chan struct{})
	slowCanceled := make(chan struct{})

	exec := &mockExecutor{
		runFn: func(ctx context.Context, command string, opts types.RunOptions) types.RunResult {
			if command == "slow" {
				close(slowStarted)
				<-ctx.Done()
				close(slowCanceled)
				return types.RunResult{
					Command:  command,
					ExitCode: 124,
					TimedOut: true,
					Error:    ctx.Err().Error(),
				}
			}
			return types.RunResult{
				Command:  command,
				ExitCode: 0,
				Stdout:   "fast-ok\n",
				Tier:     "tier0_builtin",
			}
		},
	}

	srv := NewServer(exec, &mockRunner{}, "")
	clientToServerR, clientToServerW := io.Pipe()
	serverToClientR, serverToClientW := io.Pipe()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- srv.ServeStdio(ctx, clientToServerR, serverToClientW)
		_ = serverToClientW.Close()
	}()

	rd := bufio.NewReader(serverToClientR)

	// Send slow call without waiting for its response yet.
	slowReq, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      "slow-id",
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "run",
			"arguments": map[string]any{"command": "slow"},
		},
	})
	if _, err := clientToServerW.Write(append(slowReq, '\n')); err != nil {
		t.Fatalf("write slowReq: %v", err)
	}
	<-slowStarted

	// Fast call must complete immediately while slow call is still running (no head-of-line blocking).
	fastResp := sendRPC(t, clientToServerW, rd, map[string]any{
		"jsonrpc": "2.0",
		"id":      "fast-id",
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "run",
			"arguments": map[string]any{"command": "fast"},
		},
	})
	if string(bytes.TrimSpace(fastResp.ID)) != `"fast-id"` {
		t.Fatalf("expected fast-id to overtake slow-id, got id=%s", string(fastResp.ID))
	}

	// Cancel slow call via MCP notifications/cancelled.
	cancelNotif, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/cancelled",
		"params":  map[string]any{"requestId": "slow-id", "reason": "user abort"},
	})
	if _, err := clientToServerW.Write(append(cancelNotif, '\n')); err != nil {
		t.Fatalf("write cancelNotif: %v", err)
	}

	select {
	case <-slowCanceled:
	case <-time.After(2 * time.Second):
		t.Fatalf("slow call was not canceled by notifications/cancelled")
	}

	// Drain slow call's completion response and close cleanly.
	line, err := rd.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read canceled slow response: %v", err)
	}
	var slowEnv rpcEnvelope
	if err := json.Unmarshal(line, &slowEnv); err != nil || string(bytes.TrimSpace(slowEnv.ID)) != `"slow-id"` {
		t.Fatalf("unexpected slow response: %s", string(line))
	}

	_ = clientToServerW.Close()
	if err := <-done; err != nil {
		t.Fatalf("ServeStdio returned error: %v", err)
	}
}

func TestWriteJSONStringMatchesStdlib(t *testing.T) {
	samples := []string{
		"",
		"hello world",
		`quotes " and backslash \ and tabs	newlines` + "\r\n",
		"<script>&html</script>",
		"中文 日本語 🚀",
		"\u2028line-sep\u2029para-sep",
		string([]byte{0x00, 0x01, 0x08, 0x0c, 0x1f, 0x7f}),
		string([]byte{'a', 0xff, 0xfe, 'b', 0xc3, 0x28, 'c'}), // invalid UTF-8 sequences
	}
	for _, s := range samples {
		var got bytes.Buffer
		writeJSONString(&got, s)

		var want bytes.Buffer
		enc := json.NewEncoder(&want)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(s); err != nil {
			t.Fatalf("stdlib encode %q: %v", s, err)
		}
		wantStr := strings.TrimSuffix(want.String(), "\n")
		if got.String() != wantStr {
			t.Errorf("writeJSONString(%q)\n got: %s\nwant: %s", s, got.String(), wantStr)
		}
	}
}

func TestToolCallResultSchemaLock(t *testing.T) {
	// Guard hand-rolled writeToolCallResultJSON against silent struct drift.
	if n := reflect.TypeOf(toolCallResult{}).NumField(); n != 3 {
		t.Fatalf("toolCallResult field count changed to %d; update writeToolCallResultJSON", n)
	}
	if n := reflect.TypeOf(textContent{}).NumField(); n != 2 {
		t.Fatalf("textContent field count changed to %d; update writeToolCallResultJSON", n)
	}
}

func TestFastRunEdgeCasesAndCompactIDFraming(t *testing.T) {
	exec := &mockExecutor{}
	srv := NewServer(exec, &mockRunner{}, "")

	// 1. "arguments": null / {} / invalid type must produce identical tool errors without fast-path misdispatch.
	cases := []struct {
		name        string
		params      string
		wantSubstr  string
		wantLastCmd string
	}{
		{"null arguments", `{"name":"run","arguments":null}`, "arguments object is required", ""},
		{"empty arguments", `{"name":"run","arguments":{}}`, "command is required", ""},
		{"string arguments", `{"name":"run","arguments":"bad"}`, "invalid arguments", ""},
		{"command mentioning run_batch", `{"name":"run","arguments":{"command":"echo run_batch"}}`, "exit=0", "echo run_batch"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exec.lastCommand = ""
			resp := srv.handleRequest(context.Background(), rpcRequest{
				JSONRPC: "2.0",
				ID:      json.RawMessage("1"),
				Method:  "tools/call",
				Params:  json.RawMessage(tc.params),
			})
			if resp == nil || resp.Error != nil {
				t.Fatalf("unexpected rpc error: %+v", resp)
			}
			tcRes, ok := resp.Result.(toolCallResult)
			if !ok {
				t.Fatalf("unexpected result type: %T", resp.Result)
			}
			if !strings.Contains(tcRes.Content[0].Text, tc.wantSubstr) {
				t.Fatalf("got %q, want substring %q", tcRes.Content[0].Text, tc.wantSubstr)
			}
			if tc.wantLastCmd != "" && exec.lastCommand != tc.wantLastCmd {
				t.Fatalf("exec.lastCommand = %q, want %q", exec.lastCommand, tc.wantLastCmd)
			}
		})
	}

	// 2. Multi-line raw JSON ID must be compacted so NDJSON framing stays 1 line per response.
	var buf bytes.Buffer
	writeToolCallResultJSON(&buf, json.RawMessage(" \n  \"id-1\" \r\n "), toolText("ok"))
	if strings.Count(buf.String(), "\n") != 1 {
		t.Fatalf("NDJSON framing broken by multiline ID: %q", buf.String())
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, io.ErrClosedPipe
}

func TestServeStdioCancelsWorkersOnWriteError(t *testing.T) {
	canceled := make(chan struct{})
	exec := &mockExecutor{
		runFn: func(ctx context.Context, command string, opts types.RunOptions) types.RunResult {
			if command == "block" {
				<-ctx.Done()
				close(canceled)
				return types.RunResult{Command: command, ExitCode: 130, Error: ctx.Err().Error()}
			}
			return types.RunResult{Command: command, ExitCode: 0, Stdout: "hi\n"}
		},
	}
	srv := NewServer(exec, &mockRunner{}, "")

	in := strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"run","arguments":{"command":"block"}}}` + "\n" +
			`{"jsonrpc":"2.0","id":2,"method":"ping"}` + "\n",
	)
	done := make(chan error, 1)
	go func() {
		done <- srv.ServeStdio(context.Background(), in, failingWriter{})
	}()

	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatalf("in-flight worker was not canceled after writer error")
	}
	select {
	case err := <-done:
		if !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("expected io.ErrClosedPipe, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("ServeStdio hung after writer error")
	}
}
