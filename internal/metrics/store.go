package metrics

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gofastsh/internal/types"
)

const (
	maxRecentEvents       = 500
	estSavedPerFastCmdSec = 0.120 // ~120 ms saved vs spawning a cold Windows shell per Tier-0/Tier-1 command
	estSavedPerDetached   = 25.0  // ~25 s saved per detached pipe stall prevented
)

// Compile-time check that Store implements types.MetricsRecorder.
var _ types.MetricsRecorder = (*Store)(nil)

// Store records privacy-safe execution telemetry in memory (up to 500 recent events)
// and optionally appends JSONL lines to disk.
type Store struct {
	mu       sync.Mutex
	filePath string

	totalCommands   int
	tierCounts      map[string]int
	fastTierCount   int
	cacheHits       int
	fallbacks       int
	detachedStalls  int
	totalBytesSaved int64
	totalDurationMs float64

	recent      []types.MetricsEvent
	recentHead  int // index of oldest entry once len(recent) == maxRecentEvents
	recentCount int

	asyncMode     bool
	asyncCh       chan types.MetricsEvent
	asyncDone     chan struct{}
	asyncCloseErr error
	droppedEvents atomic.Int64
	closed        bool
	closeOnce     sync.Once
}

// NewStore creates a thread-safe MetricsRecorder.
// When filePath is empty, metrics are kept in memory only.
// When filePath is non-empty and already exists, prior JSONL events are reloaded on startup.
func NewStore(filePath string) *Store {
	s := &Store{
		filePath:   strings.TrimSpace(filePath),
		tierCounts: make(map[string]int),
		recent:     make([]types.MetricsEvent, 0, 64),
	}
	if s.filePath != "" {
		s.loadExisting()
	}
	return s
}

// NewWriteOnlyStore creates a MetricsRecorder that appends new JSONL events to disk
// without reading historical events on startup (ideal for short-lived CLI runs).
func NewWriteOnlyStore(filePath string) *Store {
	return &Store{
		filePath:   strings.TrimSpace(filePath),
		tierCounts: make(map[string]int),
		recent:     make([]types.MetricsEvent, 0, 8),
	}
}

// NewAsyncStore creates a high-throughput MetricsRecorder for long-lived servers (such as MCP).
// Record() updates in-memory stats with zero disk syscalls and flushes JSONL lines asynchronously
// through a single persistent buffered file writer. Call Close() on shutdown to flush remaining events.
func NewAsyncStore(filePath string) *Store {
	fp := strings.TrimSpace(filePath)
	s := &Store{
		filePath:   fp,
		tierCounts: make(map[string]int),
		recent:     make([]types.MetricsEvent, 0, 64),
	}
	if fp != "" {
		s.asyncMode = true
		s.asyncCh = make(chan types.MetricsEvent, 1024)
		s.asyncDone = make(chan struct{})
		go s.asyncWriterLoop()
	}
	return s
}

// Close flushes any buffered asynchronous telemetry writes cleanly and returns
// the first I/O error encountered while persisting async metrics, if any.
func (s *Store) Close() error {
	if s == nil || !s.asyncMode {
		return nil
	}
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		close(s.asyncCh)
		s.mu.Unlock()
		<-s.asyncDone
	})
	return s.asyncCloseErr
}

// DroppedEvents returns the number of asynchronous telemetry events dropped
// because the background writer channel was full.
func (s *Store) DroppedEvents() int64 {
	if s == nil {
		return 0
	}
	return s.droppedEvents.Load()
}

func (s *Store) asyncWriterLoop() {
	defer close(s.asyncDone)

	var (
		f  *os.File
		bw *bufio.Writer
	)
	recordErr := func(err error) {
		if err != nil && s.asyncCloseErr == nil {
			s.asyncCloseErr = err
		}
	}
	resetWriter := func() {
		if f != nil {
			_ = f.Close()
			f = nil
		}
		bw = nil
	}
	ensureOpen := func() bool {
		if f != nil {
			return true
		}
		dir := filepath.Dir(s.filePath)
		if dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				recordErr(err)
				return false
			}
		}
		file, err := os.OpenFile(s.filePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			recordErr(err)
			return false
		}
		f = file
		bw = bufio.NewWriterSize(f, 16*1024)
		return true
	}

	writeEvent := func(ev types.MetricsEvent) {
		if !ensureOpen() {
			return
		}
		data, err := json.Marshal(ev)
		if err != nil {
			recordErr(err)
			return
		}
		data = append(data, '\n')
		if _, err := bw.Write(data); err != nil {
			recordErr(err)
			resetWriter()
		}
	}

	defer func() {
		if bw != nil {
			if err := bw.Flush(); err != nil {
				recordErr(err)
			}
		}
		if f != nil {
			if err := f.Close(); err != nil {
				recordErr(err)
			}
		}
	}()

	for ev := range s.asyncCh {
		writeEvent(ev)
		// Drain any immediately queued events in the same batch before flushing.
	drain:
		for i := 0; i < 64; i++ {
			select {
			case next, ok := <-s.asyncCh:
				if !ok {
					break drain
				}
				writeEvent(next)
			default:
				break drain
			}
		}
		if bw != nil {
			if err := bw.Flush(); err != nil {
				recordErr(err)
				resetWriter()
			}
		}
	}
}

// Record sanitizes and records a single telemetry event. Raw command arguments are never stored.
func (s *Store) Record(ev types.MetricsEvent) {
	ev.Verb = sanitizeVerb(ev.Verb)
	ev.Tier = strings.TrimSpace(ev.Tier)
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}

	s.mu.Lock()
	s.applyEventLocked(ev)
	if s.filePath != "" && !s.asyncMode {
		s.appendJSONLLocked(ev)
		s.mu.Unlock()
		return
	}
	if s.asyncMode && !s.closed {
		// Non-blocking send inside s.mu eliminates send-on-closed-channel races with Close()
		// while ensuring telemetry never stalls command execution.
		select {
		case s.asyncCh <- ev:
		default:
			s.droppedEvents.Add(1)
		}
	}
	s.mu.Unlock()
}

// Summary returns an aggregated snapshot of runtime metrics along with up to recentLimit
// most recent events in chronological order (0 returns none; <0 returns all retained up to 500).
func (s *Store) Summary(recentLimit int) types.MetricsSummary {
	s.mu.Lock()
	defer s.mu.Unlock()

	tiers := make(map[string]int, len(s.tierCounts))
	for k, v := range s.tierCounts {
		tiers[k] = v
	}

	var avgMs float64
	if s.totalCommands > 0 {
		avgMs = s.totalDurationMs / float64(s.totalCommands)
	}

	estSaved := float64(s.fastTierCount)*estSavedPerFastCmdSec + float64(s.detachedStalls)*estSavedPerDetached

	var recentCopy []types.MetricsEvent
	n := s.recentCount
	switch {
	case recentLimit == 0 || n == 0:
		recentCopy = []types.MetricsEvent{}
	default:
		want := n
		if recentLimit > 0 && recentLimit < want {
			want = recentLimit
		}
		recentCopy = make([]types.MetricsEvent, want)
		skip := n - want
		ringLen := len(s.recent)
		start := (s.recentHead + skip) % ringLen
		first := ringLen - start
		if first > want {
			first = want
		}
		copy(recentCopy[:first], s.recent[start:start+first])
		if first < want {
			copy(recentCopy[first:], s.recent[:want-first])
		}
	}

	return types.MetricsSummary{
		TotalCommands:   s.totalCommands,
		TierCounts:      tiers,
		CacheHits:       s.cacheHits,
		Fallbacks:       s.fallbacks,
		DetachedStalls:  s.detachedStalls,
		TotalBytesSaved: s.totalBytesSaved,
		AvgDurationMs:   avgMs,
		EstTimeSavedSec: estSaved,
		RecentEvents:    recentCopy,
	}
}

func (s *Store) applyEventLocked(ev types.MetricsEvent) {
	s.totalCommands++
	if ev.Tier != "" {
		s.tierCounts[ev.Tier]++
		if isFastTier(ev.Tier) {
			s.fastTierCount++
		}
	}
	if ev.CacheHit {
		s.cacheHits++
	}
	if ev.Fallback {
		s.fallbacks++
	}
	if ev.Detached {
		s.detachedStalls++
	}
	if ev.BytesSaved > 0 {
		s.totalBytesSaved += int64(ev.BytesSaved)
	}
	if ev.DurationMs > 0 {
		s.totalDurationMs += ev.DurationMs
	}

	if len(s.recent) < maxRecentEvents {
		s.recent = append(s.recent, ev)
		s.recentCount = len(s.recent)
	} else {
		// O(1), zero-allocation circular ring buffer once full.
		s.recent[s.recentHead] = ev
		s.recentHead++
		if s.recentHead == maxRecentEvents {
			s.recentHead = 0
		}
		s.recentCount = maxRecentEvents
	}
}

func (s *Store) loadExisting() {
	f, err := os.Open(s.filePath)
	if err != nil {
		return
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	// Allow reasonably large lines if needed.
	scanner.Buffer(make([]byte, 0, 16*1024), 256*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev types.MetricsEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		ev.Verb = sanitizeVerb(ev.Verb)
		s.applyEventLocked(ev)
	}
	// Best-effort startup reload: ignore truncated/oversized tail read errors.
	_ = scanner.Err()
}

func (s *Store) appendJSONLLocked(ev types.MetricsEvent) {
	dir := filepath.Dir(s.filePath)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return
		}
	}
	data, err := json.Marshal(ev)
	if err != nil {
		return
	}
	data = append(data, '\n')

	f, err := os.OpenFile(s.filePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	_, _ = f.Write(data)
	_ = f.Close()
}

func isFastTier(tier string) bool {
	lower := strings.ToLower(strings.TrimSpace(tier))
	return strings.HasPrefix(lower, "tier0") || strings.HasPrefix(lower, "tier1")
}

// sanitizeVerb ensures only a single safe command verb (never raw arguments, secrets, or paths) is recorded.
func sanitizeVerb(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "unknown"
	}

	var tok string
	if raw[0] == '"' || raw[0] == '\'' {
		quote := raw[0]
		if end := strings.IndexByte(raw[1:], quote); end >= 0 {
			tok = raw[1 : 1+end]
		} else {
			tok = raw[1:]
		}
	} else if exeTok, ok := extractWindowsExecutableToken(raw); ok {
		tok = exeTok
	} else {
		fields := strings.Fields(raw)
		if len(fields) == 0 {
			return "unknown"
		}
		tok = fields[0]
	}

	tok = strings.Trim(tok, `"'`+"`")
	// Strip shell separators if caller passed something like "echo;secret" or "cmd|arg".
	if idx := strings.IndexAny(tok, ";|&<>()=$"); idx >= 0 {
		tok = tok[:idx]
	}
	// Keep only the executable basename when a full path was provided (normalize both / and \).
	tok = strings.ReplaceAll(tok, `\`, `/`)
	if idx := strings.LastIndexByte(tok, '/'); idx >= 0 {
		tok = tok[idx+1:]
	}
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return "unknown"
	}
	if len(tok) > 64 {
		tok = tok[:64]
	}
	return tok
}

func extractWindowsExecutableToken(raw string) (string, bool) {
	// Only scan past spaces when raw starts with an explicit filesystem path (e.g. C:\..., \\server\..., /...).
	isExplicitPath := (len(raw) >= 3 && ((raw[0] >= 'A' && raw[0] <= 'Z') || (raw[0] >= 'a' && raw[0] <= 'z')) && raw[1] == ':' && (raw[2] == '\\' || raw[2] == '/')) ||
		strings.HasPrefix(raw, `\\`) ||
		strings.HasPrefix(raw, `/`) ||
		strings.HasPrefix(raw, `.\`) ||
		strings.HasPrefix(raw, `./`)
	if !isExplicitPath {
		return "", false
	}

	lower := strings.ToLower(raw)
	bestEnd := -1
	for _, ext := range []string{".exe", ".cmd", ".bat", ".ps1", ".com"} {
		idx := strings.Index(lower, ext)
		if idx <= 0 {
			continue
		}
		end := idx + len(ext)
		// Extension must end the string or be followed by whitespace / shell separator.
		if end < len(raw) && !strings.ContainsRune(" \t\r\n;|&<>", rune(raw[end])) {
			continue
		}
		// Must not cross a shell separator before the executable.
		if strings.ContainsAny(raw[:idx], ";|&<>()") {
			continue
		}
		if bestEnd < 0 || end < bestEnd {
			bestEnd = end
		}
	}
	if bestEnd > 0 {
		return raw[:bestEnd], true
	}
	return "", false
}
