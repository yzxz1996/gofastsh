package metrics

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gofastsh/internal/types"
)

func TestStoreInMemorySummaryAndEstimates(t *testing.T) {
	s := NewStore("")

	s.Record(types.MetricsEvent{
		Verb:       "rg",
		Tier:       "tier0_builtin",
		DurationMs: 4.0,
		ExitCode:   0,
		CacheHit:   true,
		BytesSaved: 1024,
	})
	s.Record(types.MetricsEvent{
		Verb:       "ls",
		Tier:       "tier0_posix",
		DurationMs: 2.0,
		ExitCode:   0,
		BytesSaved: 512,
	})
	s.Record(types.MetricsEvent{
		Verb:       "pwsh",
		Tier:       "tier1_warm",
		DurationMs: 18.0,
		ExitCode:   0,
		Fallback:   true,
	})
	s.Record(types.MetricsEvent{
		Verb:       "npm",
		Tier:       "tier2_exec",
		DurationMs: 176.0,
		ExitCode:   0,
		Detached:   true,
		BytesSaved: 4096,
	})

	sum := s.Summary(2)
	if sum.TotalCommands != 4 {
		t.Fatalf("TotalCommands = %d, want 4", sum.TotalCommands)
	}
	if sum.TierCounts["tier0_builtin"] != 1 || sum.TierCounts["tier0_posix"] != 1 ||
		sum.TierCounts["tier1_warm"] != 1 || sum.TierCounts["tier2_exec"] != 1 {
		t.Fatalf("unexpected TierCounts: %+v", sum.TierCounts)
	}
	if sum.CacheHits != 1 {
		t.Fatalf("CacheHits = %d, want 1", sum.CacheHits)
	}
	if sum.Fallbacks != 1 {
		t.Fatalf("Fallbacks = %d, want 1", sum.Fallbacks)
	}
	if sum.DetachedStalls != 1 {
		t.Fatalf("DetachedStalls = %d, want 1", sum.DetachedStalls)
	}
	if sum.TotalBytesSaved != 1024+512+4096 {
		t.Fatalf("TotalBytesSaved = %d, want %d", sum.TotalBytesSaved, 1024+512+4096)
	}
	if math.Abs(sum.AvgDurationMs-50.0) > 1e-6 {
		t.Fatalf("AvgDurationMs = %v, want 50.0", sum.AvgDurationMs)
	}
	// 3 Tier-0/Tier-1 commands * 0.120s + 1 detached stall * 25.0s = 25.360s
	wantSaved := 3*0.120 + 25.0
	if math.Abs(sum.EstTimeSavedSec-wantSaved) > 1e-6 {
		t.Fatalf("EstTimeSavedSec = %v, want %v", sum.EstTimeSavedSec, wantSaved)
	}
	if len(sum.RecentEvents) != 2 {
		t.Fatalf("len(RecentEvents) = %d, want 2", len(sum.RecentEvents))
	}
	if sum.RecentEvents[0].Verb != "pwsh" || sum.RecentEvents[1].Verb != "npm" {
		t.Fatalf("unexpected recent slice: %+v", sum.RecentEvents)
	}

	// Mutating returned summary map must not affect store state.
	sum.TierCounts["tier0_builtin"] = 999
	if s.Summary(0).TierCounts["tier0_builtin"] != 1 {
		t.Fatalf("Summary returned non-cloned TierCounts map")
	}
}

func TestStoreJSONLPersistenceReloadAndPrivacy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "telemetry", "metrics.jsonl")
	s := NewStore(path)

	s.Record(types.MetricsEvent{
		Timestamp:  time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC),
		Verb:       `curl -H "Authorization: Bearer TOP_SECRET_TOKEN" https://private.example/api`,
		Tier:       "tier2_exec",
		DurationMs: 42.5,
		BytesSaved: 200,
	})
	s.Record(types.MetricsEvent{
		Verb:       `C:\Program Files\Git\bin\git.exe commit -m "password=hunter2"`,
		Tier:       "tier0_builtin",
		DurationMs: 3.5,
		CacheHit:   true,
		BytesSaved: 300,
	})

	rawBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("failed to read JSONL file: %v", err)
	}
	raw := string(rawBytes)
	for _, secret := range []string{"TOP_SECRET_TOKEN", "Authorization", "hunter2", "private.example"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("raw command argument %q leaked into JSONL file:\n%s", secret, raw)
		}
	}

	// Append a blank line and a malformed JSON line to ensure reload skips them safely.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("open for corrupt append: %v", err)
	}
	_, _ = f.WriteString("\n{not valid json\n")
	_ = f.Close()

	// Reload into a brand-new Store instance.
	reloaded := NewStore(path)
	sum := reloaded.Summary(10)
	if sum.TotalCommands != 2 {
		t.Fatalf("reloaded TotalCommands = %d, want 2", sum.TotalCommands)
	}
	if sum.TotalBytesSaved != 500 {
		t.Fatalf("reloaded TotalBytesSaved = %d, want 500", sum.TotalBytesSaved)
	}
	if sum.CacheHits != 1 {
		t.Fatalf("reloaded CacheHits = %d, want 1", sum.CacheHits)
	}
	if len(sum.RecentEvents) != 2 {
		t.Fatalf("reloaded len(RecentEvents) = %d, want 2", len(sum.RecentEvents))
	}
	if sum.RecentEvents[0].Verb != "curl" {
		t.Fatalf("sanitized verb[0] = %q, want %q", sum.RecentEvents[0].Verb, "curl")
	}
	if sum.RecentEvents[1].Verb != "git.exe" {
		t.Fatalf("sanitized verb[1] = %q, want %q", sum.RecentEvents[1].Verb, "git.exe")
	}
}

func TestStoreRecentCap500AndConcurrency(t *testing.T) {
	path := filepath.Join(t.TempDir(), "concurrent.jsonl")
	s := NewStore(path)

	const workers = 10
	const perWorker = 60 // 600 total > 500 cap
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				s.Record(types.MetricsEvent{
					Verb:       fmt.Sprintf("cmd%d", id),
					Tier:       "tier0_builtin",
					DurationMs: 1.0,
					BytesSaved: 10,
				})
				if i%15 == 0 {
					_ = s.Summary(5)
				}
			}
		}(w)
	}
	wg.Wait()

	sum := s.Summary(-1)
	if sum.TotalCommands != workers*perWorker {
		t.Fatalf("TotalCommands = %d, want %d", sum.TotalCommands, workers*perWorker)
	}
	if len(sum.RecentEvents) != maxRecentEvents {
		t.Fatalf("len(RecentEvents) = %d, want %d", len(sum.RecentEvents), maxRecentEvents)
	}
	if sum.TotalBytesSaved != int64(workers*perWorker*10) {
		t.Fatalf("TotalBytesSaved = %d, want %d", sum.TotalBytesSaved, workers*perWorker*10)
	}
}

func TestSanitizeVerb(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"", "unknown"},
		{"git status", "git"},
		{`curl -H "Authorization: Bearer secret" https://x`, "curl"},
		{`C:\Program Files\Git\bin\git.exe commit -m "secret"`, "git.exe"},
		{`"C:\Program Files\Git\bin\git.exe" commit -m "secret"`, "git.exe"},
		{`echo C:\Program Files\foo.exe`, "echo"},
		{`/usr/local/bin/rg --hidden secret`, "rg"},
		{`echo;rm -rf /`, "echo"},
	}
	for _, tc := range tests {
		if got := sanitizeVerb(tc.in); got != tc.want {
			t.Errorf("sanitizeVerb(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestAsyncAndWriteOnlyStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "async", "metrics.jsonl")
	async := NewAsyncStore(path)
	for i := 0; i < 25; i++ {
		async.Record(types.MetricsEvent{
			Verb:       "echo",
			Tier:       "tier0_posix",
			DurationMs: 0.05,
		})
	}
	if err := async.Close(); err != nil {
		t.Fatalf("async.Close failed: %v", err)
	}
	// Idempotent second Close must not panic.
	if err := async.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}

	wo := NewWriteOnlyStore(path)
	if wo.Summary(0).TotalCommands != 0 {
		t.Fatalf("WriteOnlyStore must not reload historical events on startup")
	}
	wo.Record(types.MetricsEvent{
		Verb:       "cat",
		Tier:       "tier0_builtin",
		DurationMs: 0.1,
		CacheHit:   true,
	})

	reloaded := NewStore(path)
	sum := reloaded.Summary(0)
	if sum.TotalCommands != 26 || sum.CacheHits != 1 {
		t.Fatalf("reloaded async+writeonly mismatch: total=%d cacheHits=%d", sum.TotalCommands, sum.CacheHits)
	}
}

func TestAsyncStoreConcurrentRecordCloseNoPanic(t *testing.T) {
	for round := 0; round < 10; round++ {
		path := filepath.Join(t.TempDir(), fmt.Sprintf("race-%d.jsonl", round))
		s := NewAsyncStore(path)

		var wg sync.WaitGroup
		start := make(chan struct{})
		for g := 0; g < 16; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-start
				for i := 0; i < 200; i++ {
					s.Record(types.MetricsEvent{
						Verb:       fmt.Sprintf("w%d", id),
						Tier:       "tier0_posix",
						DurationMs: 0.01,
					})
				}
			}(g)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			time.Sleep(time.Millisecond)
			_ = s.Close()
		}()
		close(start)
		wg.Wait()

		// Recording after Close must never panic and must still update in-memory counters.
		before := s.Summary(0).TotalCommands
		s.Record(types.MetricsEvent{Verb: "post", Tier: "tier0_posix", DurationMs: 0.02})
		after := s.Summary(0).TotalCommands
		if after != before+1 {
			t.Fatalf("round %d: post-Close Record did not update memory counters (%d -> %d)", round, before, after)
		}
	}
}

func TestStoreRingBufferChronologicalOrderAfterWrap(t *testing.T) {
	s := NewStore("")
	const total = 1234
	for i := 0; i < total; i++ {
		s.Record(types.MetricsEvent{
			Verb:       fmt.Sprintf("cmd%04d", i),
			Tier:       "tier0_posix",
			DurationMs: float64(i),
		})
	}

	all := s.Summary(-1)
	if all.TotalCommands != total {
		t.Fatalf("TotalCommands = %d, want %d", all.TotalCommands, total)
	}
	if len(all.RecentEvents) != maxRecentEvents {
		t.Fatalf("len(RecentEvents) = %d, want %d", len(all.RecentEvents), maxRecentEvents)
	}
	firstExpected := total - maxRecentEvents
	for i, ev := range all.RecentEvents {
		want := fmt.Sprintf("cmd%04d", firstExpected+i)
		if ev.Verb != want {
			t.Fatalf("RecentEvents[%d].Verb = %q, want %q", i, ev.Verb, want)
		}
	}

	tail5 := s.Summary(5)
	if len(tail5.RecentEvents) != 5 {
		t.Fatalf("len(tail5) = %d, want 5", len(tail5.RecentEvents))
	}
	for i, ev := range tail5.RecentEvents {
		want := fmt.Sprintf("cmd%04d", total-5+i)
		if ev.Verb != want {
			t.Fatalf("tail5[%d].Verb = %q, want %q", i, ev.Verb, want)
		}
	}
}

func TestAsyncStoreCloseReturnsWriteError(t *testing.T) {
	// Passing an existing directory path as filePath forces os.OpenFile to fail.
	dirAsFile := t.TempDir()
	s := NewAsyncStore(dirAsFile)
	s.Record(types.MetricsEvent{Verb: "echo", Tier: "tier0_posix", DurationMs: 0.1})
	if err := s.Close(); err == nil {
		t.Fatalf("expected non-nil error from Close when metrics filePath is a directory")
	}
}
