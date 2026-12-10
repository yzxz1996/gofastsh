package cache

import (
	"bytes"
	"errors"
	"hash/fnv"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultMaxBytes       int64 = 64 << 20 // 64 MiB
	maxCacheableFileBytes int64 = 4 << 20  // 4 MiB
	numShards                   = 16
)

type cacheEntry struct {
	key       string
	normPath  string
	data      []byte
	size      int64
	modTime   time.Time
	accessSeq uint64
	prev      *cacheEntry
	next      *cacheEntry
}

type cacheShard struct {
	mu      sync.Mutex
	entries map[string]*cacheEntry
	head    *cacheEntry // MRU
	tail    *cacheEntry // LRU
	bytes   int64
}

// WalkEntry stores lightweight cached directory traversal metadata.
type WalkEntry struct {
	AbsPath  string
	RelSlash string // relative to walked root, forward-slash normalized
	Name     string
	ExtLower string // lowercased filepath.Ext(Name)
	IsDir    bool
	Depth    int // 1 for direct children of root
}

type dirTreeEntry struct {
	normRoot string
	epoch    uint64
	entries  []WalkEntry
}

// WorkspaceCache is a 16-way sharded, bounded, write-barrier-aware file cache
// with background Win32 ReadDirectoryChangesW invalidation on Windows.
// ReadFile always verifies (ModTime, Size) via os.Stat; ReadFileView(trustWatcher=true)
// and WalkDirCached rely on an active watcher plus synchronous write barriers.
type WorkspaceCache struct {
	shards        [numShards]cacheShard
	maxBytes      int64
	totalBytes    atomic.Int64
	totalEntries  atomic.Int64
	hits          atomic.Int64
	misses        atomic.Int64
	invalidations atomic.Int64
	epoch         atomic.Uint64
	accessSeq     atomic.Uint64

	watchMu         sync.RWMutex
	watchers        map[string]*dirWatcher
	closed          bool
	disableWatchers atomic.Bool

	dirMu    sync.RWMutex
	dirCache map[string]*dirTreeEntry
}

// DisableWatchers disables background OS directory watchers (ideal for one-shot CLI shims
// like fastsh-sh.exe so no ReadDirectoryChangesW handles or watcher goroutines are created).
func (c *WorkspaceCache) DisableWatchers() {
	c.disableWatchers.Store(true)
}

// Epoch returns the current monotonic write-barrier/invalidation epoch.
func (c *WorkspaceCache) Epoch() uint64 {
	return c.epoch.Load()
}

// NewWorkspaceCache creates a bounded 16-way sharded WorkspaceCache.
// If maxBytes <= 0, it defaults to 64 MiB.
func NewWorkspaceCache(maxBytes int64) *WorkspaceCache {
	if maxBytes <= 0 {
		maxBytes = defaultMaxBytes
	}
	c := &WorkspaceCache{
		maxBytes: maxBytes,
		watchers: make(map[string]*dirWatcher),
		dirCache: make(map[string]*dirTreeEntry),
	}
	for i := range c.shards {
		c.shards[i].entries = make(map[string]*cacheEntry)
	}
	return c
}

// ReadFile reads path using the cache unless fresh is true.
// It always executes a lightweight os.Stat(path) to verify (ModTime, Size),
// guaranteeing zero stale reads even if filesystem watcher notifications lag.
// Files larger than 4 MiB (or maxBytes) are read directly without caching.
func (c *WorkspaceCache) ReadFile(path string, fresh bool) ([]byte, bool, error) {
	absPath, normPath := resolveCacheKey(path)

	info, err := os.Stat(absPath)
	if err != nil {
		c.deleteKey(normPath)
		return nil, false, err
	}
	if info.IsDir() {
		// Delegate to os.ReadFile so callers get the standard platform error.
		data, rerr := os.ReadFile(absPath)
		return data, false, rerr
	}

	epochBefore := c.epoch.Load()
	size := info.Size()
	modTime := info.ModTime()

	if !fresh && size <= maxCacheableFileBytes && size <= c.maxBytes {
		if data, ok := c.getValid(normPath, size, modTime); ok {
			c.hits.Add(1)
			return data, true, nil
		}
	}

	c.misses.Add(1)
	data, err := os.ReadFile(absPath)
	if err != nil {
		c.deleteKey(normPath)
		return nil, false, err
	}

	// Only populate cache if no write barrier or watcher invalidation occurred
	// while reading from disk, and the file fits within size budgets.
	if int64(len(data)) <= maxCacheableFileBytes && int64(len(data)) <= c.maxBytes && c.epoch.Load() == epochBefore {
		// Re-verify size matches the stat snapshot; if the file grew/shrank mid-read,
		// re-stat once to capture an accurate metadata pair or skip caching.
		if int64(len(data)) == size {
			c.put(normPath, data, size, modTime)
		} else if postInfo, serr := os.Stat(absPath); serr == nil &&
			!postInfo.IsDir() &&
			postInfo.Size() == int64(len(data)) &&
			c.epoch.Load() == epochBefore {
			c.put(normPath, data, postInfo.Size(), postInfo.ModTime())
		}
	}

	return data, false, nil
}

// IsWatched reports whether path is covered by an active background directory watcher.
func (c *WorkspaceCache) IsWatched(path string) bool {
	_, normPath := resolveCacheKey(path)
	return c.isNormWatched(normPath)
}

// IsNormWatched checks watcher membership for a path already normalized via NormalizePathKey
// without invoking filepath.Abs / Win32 GetFullPathNameW.
func (c *WorkspaceCache) IsNormWatched(normPath string) bool {
	return c.isNormWatched(normPath)
}

// NormalizePathKey returns the canonical cache lookup key for an already-absolute path.
func NormalizePathKey(absPath string) string {
	clean := filepath.Clean(absPath)
	if runtime.GOOS == "windows" {
		return strings.ToLower(clean)
	}
	return clean
}

func (c *WorkspaceCache) isNormWatched(normPath string) bool {
	c.watchMu.RLock()
	defer c.watchMu.RUnlock()
	if c.closed || len(c.watchers) == 0 {
		return false
	}
	if _, exact := c.watchers[normPath]; exact {
		return true
	}
	for watchedNorm := range c.watchers {
		if isSameOrUnderDir(normPath, watchedNorm) {
			return true
		}
	}
	return false
}

// ReadFileView returns an immutable read-only view of file bytes (zero copy on cache hit).
// Callers MUST NOT mutate the returned byte slice.
// When trustWatcher is true and the file lies under an actively watched directory, warm hits
// skip os.Stat completely (invalidated by both ReadDirectoryChangesW and BumpWriteBarrier).
// Otherwise, it verifies (ModTime, Size) via os.Stat just like ReadFile.
func (c *WorkspaceCache) ReadFileView(path string, fresh bool, trustWatcher bool) ([]byte, bool, error) {
	absPath, normPath := resolveCacheKey(path)

	// Zero-syscall fast path for actively watched workspace trees (rg / outline bulk scans).
	if !fresh && trustWatcher && c.isNormWatched(normPath) {
		if data, ok := c.getViewUnchecked(normPath); ok {
			c.hits.Add(1)
			return data, true, nil
		}
	}

	info, err := os.Stat(absPath)
	if err != nil {
		c.deleteKey(normPath)
		return nil, false, err
	}
	if info.IsDir() {
		data, rerr := os.ReadFile(absPath)
		return data, false, rerr
	}

	epochBefore := c.epoch.Load()
	size := info.Size()
	modTime := info.ModTime()

	if !fresh && size <= maxCacheableFileBytes && size <= c.maxBytes {
		if data, ok := c.getValidView(normPath, size, modTime); ok {
			c.hits.Add(1)
			return data, true, nil
		}
	}

	c.misses.Add(1)
	data, err := os.ReadFile(absPath)
	if err != nil {
		c.deleteKey(normPath)
		return nil, false, err
	}

	if int64(len(data)) <= maxCacheableFileBytes && int64(len(data)) <= c.maxBytes && c.epoch.Load() == epochBefore {
		if int64(len(data)) == size {
			c.putImmutable(normPath, data, size, modTime)
		} else if postInfo, serr := os.Stat(absPath); serr == nil &&
			!postInfo.IsDir() &&
			postInfo.Size() == int64(len(data)) &&
			c.epoch.Load() == epochBefore {
			c.putImmutable(normPath, data, postInfo.Size(), postInfo.ModTime())
		}
	}

	return data, false, nil
}

// WalkDirCached returns the directory tree entries under rootAbs (skipping skipDirs).
// When an active directory watcher covers rootAbs, it caches the walked tree tagged
// with the current write-barrier epoch for zero-syscall warm scans. When watchers are
// disabled or unavailable on the platform, it walks live without caching stale trees.
func (c *WorkspaceCache) WalkDirCached(rootAbs string, skipDirs map[string]bool, fresh bool) ([]WalkEntry, bool, error) {
	absRoot, normRoot := resolveCacheKey(rootAbs)
	watchOK := c.WatchDir(absRoot) == nil && c.isNormWatched(normRoot)
	curEpoch := c.epoch.Load()

	if !fresh && watchOK {
		c.dirMu.RLock()
		ent, ok := c.dirCache[normRoot]
		c.dirMu.RUnlock()
		if ok && ent.epoch == curEpoch {
			return ent.entries, true, nil
		}
	}

	epochBefore := c.epoch.Load()
	entries := make([]WalkEntry, 0, 128)
	walkErr := filepath.WalkDir(absRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == absRoot {
				return err
			}
			return nil
		}
		if path == absRoot {
			return nil
		}
		isDir := d.IsDir()
		name := d.Name()
		if isDir && skipDirs[name] {
			return filepath.SkipDir
		}
		rel, rerr := filepath.Rel(absRoot, path)
		if rerr != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		depth := strings.Count(relSlash, "/") + 1
		ext := ""
		if !isDir {
			ext = strings.ToLower(filepath.Ext(name))
		}
		entries = append(entries, WalkEntry{
			AbsPath:  path,
			RelSlash: relSlash,
			Name:     name,
			ExtLower: ext,
			IsDir:    isDir,
			Depth:    depth,
		})
		return nil
	})
	if walkErr != nil {
		return entries, false, walkErr
	}

	if watchOK && c.epoch.Load() == epochBefore {
		c.dirMu.Lock()
		if len(c.dirCache) >= 32 {
			c.dirCache = make(map[string]*dirTreeEntry)
		}
		c.dirCache[normRoot] = &dirTreeEntry{
			normRoot: normRoot,
			epoch:    epochBefore,
			entries:  entries,
		}
		c.dirMu.Unlock()
	}

	return entries, false, nil
}

// BumpWriteBarrier synchronously increments the monotonic write epoch and
// invalidates all cached entries under dir (or all entries if dir == "")
// BEFORE returning to the caller.
func (c *WorkspaceCache) BumpWriteBarrier(dir string) {
	c.epoch.Add(1)
	var normDir string
	if strings.TrimSpace(dir) != "" {
		_, normDir = resolveCacheKey(dir)
	}

	// Synchronously invalidate overlapping directory tree snapshots.
	c.dirMu.Lock()
	if normDir == "" {
		c.dirCache = make(map[string]*dirTreeEntry)
	} else {
		for k, ent := range c.dirCache {
			if isSameOrUnderDir(ent.normRoot, normDir) || isSameOrUnderDir(normDir, ent.normRoot) {
				delete(c.dirCache, k)
			}
		}
	}
	c.dirMu.Unlock()

	var removed int64
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		if normDir == "" {
			if n := int64(len(s.entries)); n > 0 {
				removed += n
				c.totalEntries.Add(-n)
				c.totalBytes.Add(-s.bytes)
				s.entries = make(map[string]*cacheEntry)
				s.head = nil
				s.tail = nil
				s.bytes = 0
			}
		} else {
			for k, ent := range s.entries {
				if isSameOrUnderDir(ent.normPath, normDir) {
					s.unlink(ent)
					delete(s.entries, k)
					s.bytes -= ent.size
					c.totalBytes.Add(-ent.size)
					c.totalEntries.Add(-1)
					removed++
				}
			}
		}
		s.mu.Unlock()
	}

	if removed > 0 {
		c.invalidations.Add(removed)
	}
}

// InvalidateAll clears all entries from the cache and increments the write epoch.
func (c *WorkspaceCache) InvalidateAll() {
	c.BumpWriteBarrier("")
}

// Stats returns live cache telemetry.
func (c *WorkspaceCache) Stats() map[string]any {
	c.watchMu.RLock()
	watchedDirs := len(c.watchers)
	c.watchMu.RUnlock()

	return map[string]any{
		"hits":          c.hits.Load(),
		"misses":        c.misses.Load(),
		"invalidations": c.invalidations.Load(),
		"entries":       c.totalEntries.Load(),
		"bytes":         c.totalBytes.Load(),
		"max_bytes":     c.maxBytes,
		"epoch":         c.epoch.Load(),
		"watched_dirs":  watchedDirs,
	}
}

// Close stops all background directory watchers cleanly and releases OS handles.
func (c *WorkspaceCache) Close() error {
	c.watchMu.Lock()
	if c.closed {
		c.watchMu.Unlock()
		return nil
	}
	c.closed = true
	watchers := make([]*dirWatcher, 0, len(c.watchers))
	for _, w := range c.watchers {
		watchers = append(watchers, w)
	}
	c.watchers = make(map[string]*dirWatcher)
	c.watchMu.Unlock()

	var firstErr error
	for _, w := range watchers {
		if err := w.close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (c *WorkspaceCache) getValid(normPath string, size int64, modTime time.Time) ([]byte, bool) {
	data, ok := c.getValidView(normPath, size, modTime)
	if !ok {
		return nil, false
	}
	return bytes.Clone(data), true
}

func (c *WorkspaceCache) getValidView(normPath string, size int64, modTime time.Time) ([]byte, bool) {
	s := c.shardFor(normPath)
	s.mu.Lock()
	defer s.mu.Unlock()

	ent, ok := s.entries[normPath]
	if !ok {
		return nil, false
	}
	if ent.size != size || !ent.modTime.Equal(modTime) {
		s.unlink(ent)
		delete(s.entries, normPath)
		s.bytes -= ent.size
		c.totalBytes.Add(-ent.size)
		c.totalEntries.Add(-1)
		c.invalidations.Add(1)
		return nil, false
	}
	ent.accessSeq = c.accessSeq.Add(1)
	s.moveToFront(ent)
	return ent.data, true
}

func (c *WorkspaceCache) getViewUnchecked(normPath string) ([]byte, bool) {
	s := c.shardFor(normPath)
	s.mu.Lock()
	ent, ok := s.entries[normPath]
	if !ok {
		s.mu.Unlock()
		return nil, false
	}
	data := ent.data
	ent.accessSeq = c.accessSeq.Add(1)
	s.moveToFront(ent)
	s.mu.Unlock()
	return data, true
}

func (c *WorkspaceCache) put(normPath string, data []byte, size int64, modTime time.Time) {
	c.putImmutable(normPath, bytes.Clone(data), size, modTime)
}

func (c *WorkspaceCache) putImmutable(normPath string, data []byte, size int64, modTime time.Time) {
	cloned := data
	seq := c.accessSeq.Add(1)

	s := c.shardFor(normPath)
	s.mu.Lock()
	if existing, ok := s.entries[normPath]; ok {
		delta := size - existing.size
		existing.data = cloned
		existing.size = size
		existing.modTime = modTime
		existing.accessSeq = seq
		s.bytes += delta
		c.totalBytes.Add(delta)
		s.moveToFront(existing)
	} else {
		ent := &cacheEntry{
			key:       normPath,
			normPath:  normPath,
			data:      cloned,
			size:      size,
			modTime:   modTime,
			accessSeq: seq,
		}
		s.entries[normPath] = ent
		s.pushFront(ent)
		s.bytes += size
		c.totalBytes.Add(size)
		c.totalEntries.Add(1)
	}

	// Fast local eviction inside the same shard when over global budget and
	// this shard has older entries to shed.
	shardTarget := c.maxBytes / numShards
	if shardTarget < 1 {
		shardTarget = 1
	}
	for c.totalBytes.Load() > c.maxBytes && s.bytes > shardTarget && s.tail != nil && s.tail.key != normPath {
		victim := s.tail
		s.unlink(victim)
		delete(s.entries, victim.key)
		s.bytes -= victim.size
		c.totalBytes.Add(-victim.size)
		c.totalEntries.Add(-1)
	}
	s.mu.Unlock()

	if c.totalBytes.Load() > c.maxBytes {
		c.evictGlobal(normPath)
	}
}

// evictGlobal evicts globally least-recently-used entries across the 16 shards
// until totalBytes <= maxBytes, locking at most one shard at a time.
func (c *WorkspaceCache) evictGlobal(protectKey string) {
	for c.totalBytes.Load() > c.maxBytes {
		victimShard := -1
		var oldestSeq uint64 = ^uint64(0)

		for i := range c.shards {
			s := &c.shards[i]
			s.mu.Lock()
			cand := s.tail
			if cand != nil && cand.key == protectKey {
				cand = cand.prev
			}
			if cand != nil && cand.accessSeq < oldestSeq {
				oldestSeq = cand.accessSeq
				victimShard = i
			}
			s.mu.Unlock()
		}

		if victimShard < 0 {
			return
		}

		s := &c.shards[victimShard]
		s.mu.Lock()
		if c.totalBytes.Load() > c.maxBytes {
			cand := s.tail
			if cand != nil && cand.key == protectKey {
				cand = cand.prev
			}
			if cand != nil {
				s.unlink(cand)
				delete(s.entries, cand.key)
				s.bytes -= cand.size
				c.totalBytes.Add(-cand.size)
				c.totalEntries.Add(-1)
			}
		}
		s.mu.Unlock()
	}
}

func (c *WorkspaceCache) deleteKey(normPath string) {
	s := c.shardFor(normPath)
	s.mu.Lock()
	if ent, ok := s.entries[normPath]; ok {
		s.unlink(ent)
		delete(s.entries, normPath)
		s.bytes -= ent.size
		c.totalBytes.Add(-ent.size)
		c.totalEntries.Add(-1)
		c.invalidations.Add(1)
	}
	s.mu.Unlock()
}

func (c *WorkspaceCache) shardFor(key string) *cacheShard {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return &c.shards[h.Sum32()%numShards]
}

func (s *cacheShard) pushFront(e *cacheEntry) {
	e.prev = nil
	e.next = s.head
	if s.head != nil {
		s.head.prev = e
	} else {
		s.tail = e
	}
	s.head = e
}

func (s *cacheShard) unlink(e *cacheEntry) {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		s.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		s.tail = e.prev
	}
	e.prev = nil
	e.next = nil
}

func (s *cacheShard) moveToFront(e *cacheEntry) {
	if s.head == e {
		return
	}
	s.unlink(e)
	s.pushFront(e)
}

func resolveCacheKey(path string) (absPath string, normPath string) {
	if abs, err := filepath.Abs(path); err == nil {
		absPath = filepath.Clean(abs)
	} else {
		absPath = filepath.Clean(path)
	}
	normPath = absPath
	if runtime.GOOS == "windows" {
		normPath = strings.ToLower(normPath)
	}
	return absPath, normPath
}

func isSameOrUnderDir(normPath, normDir string) bool {
	if normPath == normDir {
		return true
	}
	sep := string(os.PathSeparator)
	prefix := normDir
	if !strings.HasSuffix(prefix, sep) {
		prefix += sep
	}
	return strings.HasPrefix(normPath, prefix)
}

var errCacheClosed = errors.New("workspace cache is closed")
