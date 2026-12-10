package shell

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"gofastsh/internal/types"
)

func BenchmarkEngine_Echo(b *testing.B) {
	eng := NewEngine(nil, nil, nil, nil)
	defer eng.Close()
	dir := b.TempDir()
	ctx := context.Background()
	opts := types.RunOptions{Cwd: dir}
	// Warm watcher & initial state
	if res := eng.Run(ctx, "echo hi", opts); res.ExitCode != 0 {
		b.Fatalf("warmup failed: %+v", res)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := eng.Run(ctx, "echo hi", opts)
		if res.ExitCode != 0 {
			b.Fatalf("run failed: %+v", res)
		}
	}
}

func BenchmarkEngine_PwdAndDoubleBracket(b *testing.B) {
	eng := NewEngine(nil, nil, nil, nil)
	defer eng.Close()
	dir := b.TempDir()
	f := filepath.Join(dir, "sample.txt")
	if err := os.WriteFile(f, []byte("hello world\nsecond line\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	opts := types.RunOptions{Cwd: dir}
	cmd := `pwd >/dev/null && [[ -f sample.txt ]] && echo "$BASH_VERSION"`
	if res := eng.Run(ctx, cmd, opts); res.ExitCode != 0 {
		b.Fatalf("warmup failed: %+v", res)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := eng.Run(ctx, cmd, opts)
		if res.ExitCode != 0 {
			b.Fatalf("run failed: %+v", res)
		}
	}
}

func BenchmarkEngine_CatCached(b *testing.B) {
	eng := NewEngine(nil, nil, nil, nil)
	defer eng.Close()
	dir := b.TempDir()
	f := filepath.Join(dir, "data.txt")
	if err := os.WriteFile(f, []byte("line 1\nline 2\nline 3\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	opts := types.RunOptions{Cwd: dir}
	if res := eng.Run(ctx, "cat data.txt", opts); res.ExitCode != 0 {
		b.Fatalf("warmup failed: %+v", res)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := eng.Run(ctx, "cat data.txt", opts)
		if res.ExitCode != 0 {
			b.Fatalf("run failed: %+v", res)
		}
	}
}

func BenchmarkEngine_EchoParallel(b *testing.B) {
	eng := NewEngine(nil, nil, nil, nil)
	defer eng.Close()
	dir := b.TempDir()
	ctx := context.Background()
	opts := types.RunOptions{Cwd: dir}
	if res := eng.Run(ctx, "echo hi", opts); res.ExitCode != 0 {
		b.Fatalf("warmup failed: %+v", res)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			res := eng.Run(ctx, "echo hi", opts)
			if res.ExitCode != 0 {
				b.Errorf("run failed: %+v", res)
			}
		}
	})
}
