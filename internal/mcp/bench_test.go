package mcp

import (
	"context"
	"encoding/json"
	"io"
	"testing"

	"gofastsh/internal/shell"
)

func BenchmarkServer_HandleToolsCallEcho(b *testing.B) {
	eng := shell.NewEngine(nil, nil, nil, nil)
	defer eng.Close()
	dir := b.TempDir()
	srv := NewServer(eng, nil, "")
	ctx := context.Background()

	rawParams, _ := json.Marshal(map[string]any{
		"name": "run",
		"arguments": map[string]any{
			"command": "echo hi",
			"cwd":     dir,
		},
	})
	req := rpcRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("1"),
		Method:  "tools/call",
		Params:  rawParams,
	}

	// Warmup
	if resp := srv.handleRequest(ctx, req); resp == nil || resp.Error != nil {
		b.Fatalf("warmup failed: %+v", resp)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp := srv.handleRequest(ctx, req)
		if resp == nil || resp.Error != nil {
			b.Fatalf("handleRequest failed: %+v", resp)
		}
		if err := srv.writeResponse(io.Discard, resp); err != nil {
			b.Fatalf("writeResponse failed: %v", err)
		}
	}
}
