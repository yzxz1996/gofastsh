package cache

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestWorkspaceCacheHitMissAndFresh(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "sample.txt")
	want := []byte("hello workspace cache\n")
	if err := os.WriteFile(f, want, 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}

	c := NewWorkspaceCache(0) // default 64 MiB
	defer func() {
		if err := c.Close(); err != nil {
			t.Fatalf("close cache: %v", err)
		}
	}()

	// 1st read: miss
	got, hit, err := c.ReadFile(f, false)
	if err != nil {
		t.Fatalf("read 1: %v", err)
	}
	if hit {
		t.Fatalf("expected miss on first read, got hit")
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("data mismatch: got %q, want %q", got, want)
	}

	// Mutating returned slice must not corrupt cached data.
	got[0] = 'X'

	// 2nd read: hit with pristine data
	got2, hit2, err := c.ReadFile(f, false)
	if err != nil {
		t.Fatalf("read 2: %v", err)
	}
	if !hit2 {
		t.Fatalf("expected hit on second read, got miss")
	}
	if !bytes.Equal(got2, want) {
		t.Fatalf("cached data was mutated: got %q, want %q", got2, want)
	}

	// 3rd read with fresh=true: must bypass cache (hit=false)
	got3, hit3, err := c.ReadFile(f, true)
	if err != nil {
		t.Fatalf("read 3 fresh: %v", err)
	}
	if hit3 {
		t.Fatalf("expected hit=false when fresh=true")
	}
	if !bytes.Equal(got3, want) {
		t.Fatalf("fresh read mismatch: got %q, want %q", got3, want)
	}

	stats := c.Stats()
	if stats["hits"].(int64) != 1 {
		t.Fatalf("expected hits=1, got %v", stats["hits"])
	}
	if stats["misses"].(int64) != 2 {
		t.Fatalf("expected misses=2, got %v", stats["misses"])
	}
	if stats["entries"].(int64) != 1 {
		t.Fatalf("expected entries=1, got %v", stats["entries"])
	}
	if stats["bytes"].(int64) != int64(len(want)) {
		t.Fatalf("expected bytes=%d, got %v", len(want), stats["bytes"])
	}
}

func TestWorkspaceCacheEvictionSmallMaxBytes(t *testing.T) {
	dir := t.TempDir()
	// Budget fits at most 2 files of 40 bytes each (80 bytes <= 90 bytes), not 3 (120 bytes > 90 bytes).
	c := NewWorkspaceCache(90)
	defer c.Close()

	files := make([]string, 3)
	for i := range files {
		p := filepath.Join(dir, fmt.Sprintf("file_%d.txt", i))
		content := bytes.Repeat([]byte{byte('a' + i)}, 40)
		if err := os.WriteFile(p, content, 0o644); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
		files[i] = p
	}

	// Populate file 0 and file 1.
	if _, hit, err := c.ReadFile(files[0], false); err != nil || hit {
		t.Fatalf("read file 0: hit=%v err=%v", hit, err)
	}
	if _, hit, err := c.ReadFile(files[1], false); err != nil || hit {
		t.Fatalf("read file 1: hit=%v err=%v", hit, err)
	}
	// Touch file 0 so file 1 becomes the globally oldest LRU entry.
	if _, hit, err := c.ReadFile(files[0], false); err != nil || !hit {
		t.Fatalf("touch file 0 expected hit: hit=%v err=%v", hit, err)
	}

	// Insert file 2 -> should evict file 1 (LRU), keeping file 0 and file 2 within 90 bytes.
	if _, hit, err := c.ReadFile(files[2], false); err != nil || hit {
		t.Fatalf("read file 2: hit=%v err=%v", hit, err)
	}

	stats := c.Stats()
	if gotBytes := stats["bytes"].(int64); gotBytes > 90 {
		t.Fatalf("cache exceeded maxBytes: got %d > 90", gotBytes)
	}
	if gotEntries := stats["entries"].(int64); gotEntries != 2 {
		t.Fatalf("expected 2 entries after eviction, got %d", gotEntries)
	}

	// File 0 and File 2 should hit; File 1 should miss (evicted).
	if _, hit, err := c.ReadFile(files[0], false); err != nil || !hit {
		t.Fatalf("expected file 0 to remain cached, hit=%v err=%v", hit, err)
	}
	if _, hit, err := c.ReadFile(files[2], false); err != nil || !hit {
		t.Fatalf("expected file 2 to remain cached, hit=%v err=%v", hit, err)
	}
	if _, hit, err := c.ReadFile(files[1], false); err != nil || hit {
		t.Fatalf("expected file 1 to have been evicted (miss), hit=%v err=%v", hit, err)
	}
}

func TestWorkspaceCacheZeroStaleReadOnDiskModify(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "mutable.txt")

	v1 := []byte("version-one")
	if err := os.WriteFile(f, v1, 0o644); err != nil {
		t.Fatalf("write v1: %v", err)
	}

	c := NewWorkspaceCache(1 << 20)
	defer c.Close()

	// Warm cache.
	got1, hit1, err := c.ReadFile(f, false)
	if err != nil || hit1 || !bytes.Equal(got1, v1) {
		t.Fatalf("initial read failed: got=%q hit=%v err=%v", got1, hit1, err)
	}
	// Verify hit.
	if _, hit, err := c.ReadFile(f, false); err != nil || !hit {
		t.Fatalf("expected cache hit before modify: hit=%v err=%v", hit, err)
	}

	// Modify file directly on disk (different size) with NO watcher running.
	v2 := []byte("version-two-longer-payload")
	if err := os.WriteFile(f, v2, 0o644); err != nil {
		t.Fatalf("write v2: %v", err)
	}
	got2, hit2, err := c.ReadFile(f, false)
	if err != nil {
		t.Fatalf("read v2: %v", err)
	}
	if hit2 {
		t.Fatalf("expected miss after disk modification, got stale hit")
	}
	if !bytes.Equal(got2, v2) {
		t.Fatalf("stale data returned: got %q, want %q", got2, v2)
	}

	// Modify file directly on disk with SAME size and bumped ModTime.
	v3 := []byte("VERSION-TWO-LONGER-PAYLOAD")
	if err := os.WriteFile(f, v3, 0o644); err != nil {
		t.Fatalf("write v3: %v", err)
	}
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(f, future, future); err != nil {
		t.Fatalf("chtimes v3: %v", err)
	}
	got3, hit3, err := c.ReadFile(f, false)
	if err != nil {
		t.Fatalf("read v3: %v", err)
	}
	if hit3 {
		t.Fatalf("expected miss after same-size modtime update, got stale hit")
	}
	if !bytes.Equal(got3, v3) {
		t.Fatalf("stale data returned after same-size modify: got %q, want %q", got3, v3)
	}
}

func TestWorkspaceCacheBumpWriteBarrierAndInvalidateAll(t *testing.T) {
	root := t.TempDir()
	dirA := filepath.Join(root, "dirA")
	dirB := filepath.Join(root, "dirB")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirB, 0o755); err != nil {
		t.Fatal(err)
	}
	fileA := filepath.Join(dirA, "a.txt")
	fileB := filepath.Join(dirB, "b.txt")
	if err := os.WriteFile(fileA, []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fileB, []byte("beta"), 0o644); err != nil {
		t.Fatal(err)
	}

	c := NewWorkspaceCache(1 << 20)
	defer c.Close()

	// Warm both files.
	_, _, _ = c.ReadFile(fileA, false)
	_, _, _ = c.ReadFile(fileB, false)
	if _, hit, _ := c.ReadFile(fileA, false); !hit {
		t.Fatal("expected fileA hit before barrier")
	}
	if _, hit, _ := c.ReadFile(fileB, false); !hit {
		t.Fatal("expected fileB hit before barrier")
	}

	epochBefore := c.Stats()["epoch"].(uint64)
	c.BumpWriteBarrier(dirA)
	epochAfter := c.Stats()["epoch"].(uint64)
	if epochAfter != epochBefore+1 {
		t.Fatalf("expected epoch to increment from %d to %d, got %d", epochBefore, epochBefore+1, epochAfter)
	}

	// fileA must miss immediately; fileB must still hit.
	if _, hit, err := c.ReadFile(fileA, false); err != nil || hit {
		t.Fatalf("expected fileA miss after BumpWriteBarrier(dirA), hit=%v err=%v", hit, err)
	}
	if _, hit, err := c.ReadFile(fileB, false); err != nil || !hit {
		t.Fatalf("expected fileB to remain cached after BumpWriteBarrier(dirA), hit=%v err=%v", hit, err)
	}

	// InvalidateAll clears everything.
	c.InvalidateAll()
	if entries := c.Stats()["entries"].(int64); entries != 0 {
		t.Fatalf("expected 0 entries after InvalidateAll, got %d", entries)
	}
	if _, hit, err := c.ReadFile(fileB, false); err != nil || hit {
		t.Fatalf("expected fileB miss after InvalidateAll, hit=%v err=%v", hit, err)
	}
}

func TestWorkspaceCacheWatcherAndCleanClose(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "watched.txt")
	if err := os.WriteFile(f, []byte("initial"), 0o644); err != nil {
		t.Fatal(err)
	}

	c := NewWorkspaceCache(1 << 20)
	if err := c.WatchDir(dir); err != nil {
		t.Fatalf("WatchDir failed: %v", err)
	}
	// Duplicate WatchDir should be a safe no-op.
	if err := c.WatchDir(dir); err != nil {
		t.Fatalf("duplicate WatchDir failed: %v", err)
	}

	if _, _, err := c.ReadFile(f, false); err != nil {
		t.Fatal(err)
	}
	if _, hit, err := c.ReadFile(f, false); err != nil || !hit {
		t.Fatalf("expected hit before external write, hit=%v err=%v", hit, err)
	}

	epochBefore := c.Stats()["epoch"].(uint64)
	if err := os.WriteFile(f, []byte("updated-via-fs"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Wait briefly for Win32 ReadDirectoryChangesW notification to bump epoch.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if c.Stats()["epoch"].(uint64) > epochBefore {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if c.Stats()["epoch"].(uint64) <= epochBefore {
		t.Fatalf("expected watcher to bump epoch after file write (still %d)", epochBefore)
	}

	// Ensure Close exits cleanly without hanging.
	closed := make(chan error, 1)
	go func() {
		closed <- c.Close()
	}()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("WorkspaceCache.Close() hung!")
	}
}

func TestWorkspaceCacheConcurrentReadsAndBarriers(t *testing.T) {
	dir := t.TempDir()
	var paths []string
	for i := 0; i < 8; i++ {
		p := filepath.Join(dir, fmt.Sprintf("f%d.txt", i))
		if err := os.WriteFile(p, []byte(fmt.Sprintf("payload-%d", i)), 0o644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}

	c := NewWorkspaceCache(256)
	defer c.Close()

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				p := paths[(id+i)%len(paths)]
				data, _, err := c.ReadFile(p, i%10 == 0)
				if err != nil {
					t.Errorf("ReadFile error: %v", err)
					return
				}
				if len(data) == 0 {
					t.Errorf("empty data for %s", p)
					return
				}
				if i%15 == 0 {
					c.BumpWriteBarrier(dir)
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestWorkspaceCacheWalkDirCachedAndWatchedView(t *testing.T) {
	dir := t.TempDir()
	f1 := filepath.Join(dir, "a.go")
	if err := os.WriteFile(f1, []byte("package a\nfunc Hello() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	c := NewWorkspaceCache(1 << 20)
	defer c.Close()

	ents1, hit1, err := c.WalkDirCached(dir, nil, false)
	if err != nil || hit1 || len(ents1) != 1 {
		t.Fatalf("expected cold walk len=1, got hit=%v len=%d err=%v", hit1, len(ents1), err)
	}
	ents2, hit2, err := c.WalkDirCached(dir, nil, false)
	if err != nil || !hit2 || len(ents2) != 1 {
		t.Fatalf("expected warm dir cache hit, got hit=%v len=%d err=%v", hit2, len(ents2), err)
	}

	// Watched ReadFileView populates then serves zero-syscall RAM hits.
	b1, rhit1, err := c.ReadFileView(f1, false, true)
	if err != nil || rhit1 || !bytes.Contains(b1, []byte("Hello")) {
		t.Fatalf("expected cold ReadFileView miss, got hit=%v err=%v", rhit1, err)
	}
	b2, rhit2, err := c.ReadFileView(f1, false, true)
	if err != nil || !rhit2 || !bytes.Equal(b1, b2) {
		t.Fatalf("expected warm watched ReadFileView hit, got hit=%v err=%v", rhit2, err)
	}

	// Creating a new file and bumping write barrier invalidates dir cache synchronously.
	f2 := filepath.Join(dir, "b.go")
	if err := os.WriteFile(f2, []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c.BumpWriteBarrier(dir)
	ents3, hit3, err := c.WalkDirCached(dir, nil, false)
	if err != nil || hit3 || len(ents3) != 2 {
		t.Fatalf("expected fresh walk len=2 after write barrier, got hit=%v len=%d err=%v", hit3, len(ents3), err)
	}
}

func TestWorkspaceCacheDisableWatchersWalkDirNoStaleAndMissingRoot(t *testing.T) {
	dir := t.TempDir()
	f1 := filepath.Join(dir, "a.go")
	if err := os.WriteFile(f1, []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	c := NewWorkspaceCache(1 << 20)
	defer c.Close()
	c.DisableWatchers()

	ents1, hit1, err := c.WalkDirCached(dir, nil, false)
	if err != nil || hit1 || len(ents1) != 1 {
		t.Fatalf("walk 1: hit=%v len=%d err=%v", hit1, len(ents1), err)
	}

	// Add a file on disk WITHOUT BumpWriteBarrier; with watchers disabled WalkDirCached must NOT serve stale tree.
	f2 := filepath.Join(dir, "b.go")
	if err := os.WriteFile(f2, []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ents2, hit2, err := c.WalkDirCached(dir, nil, false)
	if err != nil || hit2 || len(ents2) != 2 {
		t.Fatalf("expected live walk len=2 when watchers disabled, got hit=%v len=%d err=%v", hit2, len(ents2), err)
	}

	// Missing root must propagate OS error rather than returning empty slice with nil error.
	if _, _, err := c.WalkDirCached(filepath.Join(dir, "does-not-exist"), nil, false); err == nil {
		t.Fatalf("expected error for missing WalkDirCached root, got nil")
	}
}

func TestWorkspaceCacheWatcherEvictsOnDirDelete(t *testing.T) {
	parent := t.TempDir()
	sub := filepath.Join(parent, "ephemeral")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	c := NewWorkspaceCache(1 << 20)
	defer c.Close()

	if err := c.WatchDir(sub); err != nil {
		t.Fatalf("WatchDir(sub): %v", err)
	}
	if !c.IsWatched(sub) {
		t.Fatalf("expected sub to be watched")
	}

	// Delete the watched directory; the watcher should exit and evict itself cleanly.
	if err := os.Remove(sub); err != nil {
		t.Skipf("OS prevented removing watched directory directly: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !c.IsWatched(sub) && c.Stats()["watched_dirs"].(int) == 0 {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("dead watcher was not evicted after directory deletion (IsWatched=%v watched_dirs=%v)",
		c.IsWatched(sub), c.Stats()["watched_dirs"])
}
