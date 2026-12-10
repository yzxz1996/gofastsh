package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"gofastsh/internal/types"
)

type mockRecorder struct {
	summary types.MetricsSummary
}

func (m *mockRecorder) Record(ev types.MetricsEvent) {}
func (m *mockRecorder) Summary(recentLimit int) types.MetricsSummary {
	return m.summary
}

type mockRunner struct {
	mu       sync.Mutex
	sessions []types.SessionInfo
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
			m.sessions = append(m.sessions[:i], m.sessions[i+1:]...)
			return nil
		}
	}
	return fmt.Errorf("session %q not found", id)
}
func (m *mockRunner) Close() error { return nil }

func TestRejectsNonLoopbackAddresses(t *testing.T) {
	def, err := validateLoopbackAddr("")
	if err != nil || def != "127.0.0.1:17890" {
		t.Fatalf("expected empty addr to default to 127.0.0.1:17890, got %q (err=%v)", def, err)
	}

	srv := NewServer(nil, nil)
	badAddrs := []string{
		"0.0.0.0:17890",
		":17890",
		"[::]:17890",
		"192.168.1.10:17890",
		"localhost:17890",
		"example.com:8080",
	}
	for _, addr := range badAddrs {
		if _, _, err := srv.Start(context.Background(), addr); err == nil {
			t.Errorf("expected Start(%q) to reject non-127.0.0.1 host, but it succeeded", addr)
		}
	}
}

func TestDashboardAPIAndCSRF(t *testing.T) {
	rec := &mockRecorder{
		summary: types.MetricsSummary{
			TotalCommands: 10,
			TierCounts: map[string]int{
				"tier0_builtin": 6,
				"tier0_posix":   2,
				"tier1_warm":    1,
				"tier2_exec":    1,
			},
			CacheHits:       3,
			Fallbacks:       2,
			DetachedStalls:  1,
			TotalBytesSaved: 8192,
			AvgDurationMs:   1.75,
			EstTimeSavedSec: 2.1,
			RecentEvents: []types.MetricsEvent{
				{
					Timestamp:  time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC),
					Verb:       "cat",
					Tier:       "tier0_builtin",
					DurationMs: 0.4,
					ExitCode:   0,
					CacheHit:   true,
					BytesSaved: 1024,
				},
			},
		},
	}

	runner := &mockRunner{
		sessions: []types.SessionInfo{
			{
				ID:        "orphan-7",
				Kind:      "detached_child",
				PID:       7777,
				Command:   "ping -n 6 127.0.0.1",
				Cwd:       `D:\search`,
				StartedAt: time.Date(2026, 12, 9, 15, 1, 0, 0, time.UTC),
				Alive:     true,
			},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv := NewServer(rec, runner)
	boundAddr, token, err := srv.Start(ctx, "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer srv.Close()

	if !strings.HasPrefix(boundAddr, "127.0.0.1:") {
		t.Fatalf("expected 127.0.0.1 binding, got %q", boundAddr)
	}
	if len(token) != 32 {
		t.Fatalf("expected 32-char hex token, got len=%d (%q)", len(token), token)
	}

	baseURL := "http://" + boundAddr
	client := &http.Client{Timeout: 5 * time.Second}

	// 1. GET /
	resp, err := client.Get(baseURL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status=%d, want 200", resp.StatusCode)
	}
	html := string(body)
	for _, needle := range []string{
		"Total Commands",
		"Tier Distribution",
		"Cache Hit Rate",
		"Fallback Rate",
		"Detached Stalls Prevented",
		"Bytes Saved",
		"Est. Time Saved",
		"Active Sessions",
		"Recent Events",
		"X-GoFastsh-Token",
		token,
	} {
		if !strings.Contains(html, needle) {
			t.Errorf("dashboard HTML missing %q", needle)
		}
	}

	// 2. GET /api/stats
	resp, err = client.Get(baseURL + "/api/stats")
	if err != nil {
		t.Fatalf("GET /api/stats: %v", err)
	}
	var st statsResponse
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		t.Fatalf("decode /api/stats: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/stats status=%d, want 200", resp.StatusCode)
	}
	if st.TotalCommands != 10 || st.CacheHits != 3 || st.Fallbacks != 2 || st.DetachedStalls != 1 {
		t.Fatalf("unexpected stats payload: %+v", st)
	}
	if st.CacheHitRate != 0.3 || st.FallbackRate != 0.2 {
		t.Fatalf("unexpected rates: cache=%.2f fallback=%.2f", st.CacheHitRate, st.FallbackRate)
	}

	// 3. GET /api/sessions
	resp, err = client.Get(baseURL + "/api/sessions")
	if err != nil {
		t.Fatalf("GET /api/sessions: %v", err)
	}
	var sessResp sessionsResponse
	if err := json.NewDecoder(resp.Body).Decode(&sessResp); err != nil {
		t.Fatalf("decode /api/sessions: %v", err)
	}
	resp.Body.Close()
	if len(sessResp.Sessions) != 1 || sessResp.Sessions[0].ID != "orphan-7" {
		t.Fatalf("unexpected sessions: %+v", sessResp.Sessions)
	}

	// 4. POST /api/sessions/kill without token -> 403 Forbidden
	reqNoTok, _ := http.NewRequest(http.MethodPost, baseURL+"/api/sessions/kill", bytes.NewBufferString(`{"id":"orphan-7"}`))
	reqNoTok.Header.Set("Content-Type", "application/json")
	resp, err = client.Do(reqNoTok)
	if err != nil {
		t.Fatalf("POST kill without token: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 without token, got %d", resp.StatusCode)
	}
	if len(runner.ListSessions()) != 1 {
		t.Fatalf("session must not be killed without token")
	}

	// 5. POST /api/sessions/kill with wrong token -> 403 Forbidden
	reqBadTok, _ := http.NewRequest(http.MethodPost, baseURL+"/api/sessions/kill", bytes.NewBufferString(`{"id":"orphan-7"}`))
	reqBadTok.Header.Set("Content-Type", "application/json")
	reqBadTok.Header.Set("X-GoFastsh-Token", "deadbeef")
	resp, err = client.Do(reqBadTok)
	if err != nil {
		t.Fatalf("POST kill bad token: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 with wrong token, got %d", resp.StatusCode)
	}

	// 6. POST /api/sessions/kill with valid token -> 200 OK
	reqGoodTok, _ := http.NewRequest(http.MethodPost, baseURL+"/api/sessions/kill", bytes.NewBufferString(`{"id":"orphan-7"}`))
	reqGoodTok.Header.Set("Content-Type", "application/json")
	reqGoodTok.Header.Set("X-GoFastsh-Token", token)
	resp, err = client.Do(reqGoodTok)
	if err != nil {
		t.Fatalf("POST kill good token: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with valid token, got %d", resp.StatusCode)
	}
	if len(runner.ListSessions()) != 0 {
		t.Fatalf("expected session orphan-7 to be killed")
	}
}
