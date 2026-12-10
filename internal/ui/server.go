package ui

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"gofastsh/internal/types"
)

const (
	defaultAddr = "127.0.0.1:17890"
	tokenHeader = "X-GoFastsh-Token"
)

// Server serves the local loopback-only observability dashboard and JSON API.
type Server struct {
	recorder types.MetricsRecorder
	runner   types.ProcessRunner

	mu      sync.Mutex
	token   string
	httpSrv *http.Server
	ln      net.Listener
}

// NewServer creates a local UI server backed by recorder and runner.
func NewServer(recorder types.MetricsRecorder, runner types.ProcessRunner) *Server {
	return &Server{
		recorder: recorder,
		runner:   runner,
	}
}

type statsResponse struct {
	types.MetricsSummary
	CacheHitRate float64 `json:"cache_hit_rate"`
	FallbackRate float64 `json:"fallback_rate"`
}

type sessionsResponse struct {
	Sessions []types.SessionInfo `json:"sessions"`
}

type killSessionRequest struct {
	ID string `json:"id"`
}

// Start binds strictly to 127.0.0.1, generates a per-session CSRF token, and serves until ctx is cancelled.
func (s *Server) Start(ctx context.Context, addr string) (boundAddr string, token string, err error) {
	if ctx == nil {
		ctx = context.Background()
	}

	targetAddr, err := validateLoopbackAddr(addr)
	if err != nil {
		return "", "", err
	}

	tok, err := generateToken()
	if err != nil {
		return "", "", fmt.Errorf("generate session token: %w", err)
	}

	ln, err := net.Listen("tcp", targetAddr)
	if err != nil {
		return "", "", fmt.Errorf("listen %s: %w", targetAddr, err)
	}

	s.mu.Lock()
	if s.httpSrv != nil {
		s.mu.Unlock()
		_ = ln.Close()
		return "", "", errors.New("ui server already started")
	}
	s.token = tok
	s.ln = ln

	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/stats", s.handleStats)
	mux.HandleFunc("/api/sessions", s.handleSessions)
	mux.HandleFunc("/api/sessions/kill", s.handleKillSession)

	httpSrv := &http.Server{
		Handler:           withSecurityHeaders(mux),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	s.httpSrv = httpSrv
	s.mu.Unlock()

	go func() {
		_ = httpSrv.Serve(ln)
	}()

	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	}()

	return ln.Addr().String(), tok, nil
}

// Close shuts down the HTTP server immediately if running.
func (s *Server) Close() error {
	s.mu.Lock()
	srv := s.httpSrv
	s.mu.Unlock()
	if srv == nil {
		return nil
	}
	shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return srv.Shutdown(shutCtx)
}

func validateLoopbackAddr(addr string) (string, error) {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		return defaultAddr, nil
	}
	host, port, err := net.SplitHostPort(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid listen address %q: %w", addr, err)
	}
	if host != "127.0.0.1" {
		return "", fmt.Errorf("refusing non-loopback host %q: ui must bind strictly to 127.0.0.1", host)
	}
	if strings.TrimSpace(port) == "" {
		return "", fmt.Errorf("invalid listen address %q: missing port", addr)
	}
	return net.JoinHostPort(host, port), nil
}

func generateToken() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	s.mu.Lock()
	tok := s.token
	s.mu.Unlock()

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'")
	page := strings.Replace(dashboardHTML, "__GOFASTSH_TOKEN__", tok, 1)
	_, _ = io.WriteString(w, page)
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	var summary types.MetricsSummary
	if s.recorder != nil {
		summary = s.recorder.Summary(50)
	}
	if summary.TierCounts == nil {
		summary.TierCounts = map[string]int{}
	}
	if summary.RecentEvents == nil {
		summary.RecentEvents = []types.MetricsEvent{}
	}

	resp := statsResponse{MetricsSummary: summary}
	if summary.TotalCommands > 0 {
		resp.CacheHitRate = float64(summary.CacheHits) / float64(summary.TotalCommands)
		resp.FallbackRate = float64(summary.Fallbacks) / float64(summary.TotalCommands)
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	var sessions []types.SessionInfo
	if s.runner != nil {
		sessions = s.runner.ListSessions()
	}
	if sessions == nil {
		sessions = []types.SessionInfo{}
	}
	writeJSON(w, http.StatusOK, sessionsResponse{Sessions: sessions})
}

func (s *Server) handleKillSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	s.mu.Lock()
	expected := s.token
	s.mu.Unlock()

	provided := r.Header.Get(tokenHeader)
	if len(provided) == 0 || subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) != 1 {
		writeJSONError(w, http.StatusForbidden, "missing or invalid X-GoFastsh-Token")
		return
	}

	if s.runner == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "process runner not configured")
		return
	}

	var req killSessionRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, 4096))
	if err := dec.Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid json body: "+err.Error())
		return
	}
	req.ID = strings.TrimSpace(req.ID)
	if req.ID == "" {
		writeJSONError(w, http.StatusBadRequest, "session id is required")
		return
	}

	if err := s.runner.KillSession(req.ID); err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": req.ID})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

const dashboardHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>gofastsh — Honest Local Observability</title>
<style>
  :root {
    --bg: #0f1419;
    --panel: #161d26;
    --border: #263241;
    --text: #e6edf3;
    --muted: #8b9bb0;
    --accent: #38bdf8;
    --good: #34d399;
    --warn: #fbbf24;
    --bad: #f87171;
  }
  * { box-sizing: border-box; }
  body {
    margin: 0;
    padding: 20px;
    background: var(--bg);
    color: var(--text);
    font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, monospace;
    line-height: 1.45;
  }
  header {
    display: flex;
    justify-content: space-between;
    align-items: center;
    border-bottom: 1px solid var(--border);
    padding-bottom: 12px;
    margin-bottom: 18px;
  }
  h1 { margin: 0; font-size: 20px; }
  h2 { margin: 0 0 10px 0; font-size: 14px; color: var(--muted); text-transform: uppercase; letter-spacing: .05em; }
  .sub { color: var(--muted); font-size: 12px; }
  .grid {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(170px, 1fr));
    gap: 12px;
    margin-bottom: 18px;
  }
  .card {
    background: var(--panel);
    border: 1px solid var(--border);
    border-radius: 8px;
    padding: 12px 14px;
  }
  .card .label { font-size: 12px; color: var(--muted); }
  .card .value { font-size: 22px; font-weight: 700; margin-top: 4px; }
  .card .hint { font-size: 11px; color: var(--muted); margin-top: 2px; }
  .warn { color: var(--warn); }
  .good { color: var(--good); }
  .bad { color: var(--bad); }
  .panel {
    background: var(--panel);
    border: 1px solid var(--border);
    border-radius: 8px;
    padding: 14px;
    margin-bottom: 18px;
    overflow-x: auto;
  }
  .tier-row { display: flex; align-items: center; gap: 10px; margin: 6px 0; font-size: 13px; }
  .tier-name { width: 130px; color: var(--muted); }
  .tier-bar-wrap { flex: 1; background: #0b1015; border-radius: 4px; height: 10px; overflow: hidden; }
  .tier-bar { background: var(--accent); height: 100%; min-width: 2px; }
  .tier-val { width: 95px; text-align: right; }
  table { width: 100%; border-collapse: collapse; font-size: 12px; }
  th, td { text-align: left; padding: 7px 8px; border-bottom: 1px solid var(--border); white-space: nowrap; }
  th { color: var(--muted); font-weight: 600; }
  button {
    background: #1f2b38;
    color: var(--text);
    border: 1px solid var(--border);
    border-radius: 5px;
    padding: 5px 10px;
    cursor: pointer;
    font-size: 12px;
  }
  button:hover { border-color: var(--accent); }
  button.kill { border-color: #7f1d1d; color: var(--bad); }
  button.kill:hover { background: #450a0a; }
  .pill { display: inline-block; padding: 1px 6px; border-radius: 4px; font-size: 11px; background: #1f2b38; }
</style>
</head>
<body>
  <header>
    <div>
      <h1>gofastsh — Local Observability</h1>
      <div class="sub">127.0.0.1 loopback only &middot; Honest runtime metrics (including fallbacks)</div>
    </div>
    <div>
      <button id="refreshBtn" type="button">Refresh</button>
    </div>
  </header>

  <section class="grid">
    <div class="card"><div class="label">Total Commands</div><div class="value" id="mTotal">0</div><div class="hint" id="mAvg">avg 0.0 ms</div></div>
    <div class="card"><div class="label">Cache Hit Rate</div><div class="value good" id="mCache">0.0%</div><div class="hint" id="mCacheCount">0 hits</div></div>
    <div class="card"><div class="label">Fallback Rate</div><div class="value warn" id="mFallback">0.0%</div><div class="hint" id="mFallbackCount">0 fallbacks</div></div>
    <div class="card"><div class="label">Detached Stalls Prevented</div><div class="value" id="mDetached">0</div><div class="hint">pipe-stall recoveries</div></div>
    <div class="card"><div class="label">Bytes Saved</div><div class="value" id="mBytes">0 B</div><div class="hint">trimmed output</div></div>
    <div class="card"><div class="label">Est. Time Saved</div><div class="value good" id="mTime">0.0 s</div><div class="hint">vs cold shell spawns</div></div>
  </section>

  <section class="panel">
    <h2>Tier Distribution</h2>
    <div id="tiers">No commands recorded yet.</div>
  </section>

  <section class="panel">
    <h2>Active Sessions</h2>
    <table>
      <thead>
        <tr><th>ID</th><th>Kind</th><th>PID</th><th>Alive</th><th>Started</th><th>Cwd</th><th>Command</th><th>Action</th></tr>
      </thead>
      <tbody id="sessionsBody"></tbody>
    </table>
  </section>

  <section class="panel">
    <h2>Recent Events</h2>
    <table>
      <thead>
        <tr><th>Time</th><th>Verb</th><th>Tier</th><th>Duration</th><th>Exit</th><th>Flags</th><th>Bytes Saved</th></tr>
      </thead>
      <tbody id="eventsBody"></tbody>
    </table>
  </section>

<script>
(function() {
  const TOKEN = "__GOFASTSH_TOKEN__";

  function fmtBytes(n) {
    if (!n || n <= 0) return "0 B";
    const units = ["B", "KB", "MB", "GB"];
    let i = 0, v = n;
    while (v >= 1024 && i < units.length - 1) { v /= 1024; i++; }
    return (i === 0 ? v : v.toFixed(1)) + " " + units[i];
  }

  function cell(text) {
    const td = document.createElement("td");
    td.textContent = text;
    return td;
  }

  function renderTiers(total, tierCounts) {
    const el = document.getElementById("tiers");
    el.textContent = "";
    const keys = Object.keys(tierCounts || {}).sort();
    if (keys.length === 0) {
      el.textContent = "No commands recorded yet.";
      return;
    }
    for (const k of keys) {
      const count = tierCounts[k] || 0;
      const pct = total > 0 ? (count * 100 / total) : 0;
      const row = document.createElement("div");
      row.className = "tier-row";

      const name = document.createElement("div");
      name.className = "tier-name";
      name.textContent = k;

      const wrap = document.createElement("div");
      wrap.className = "tier-bar-wrap";
      const bar = document.createElement("div");
      bar.className = "tier-bar";
      bar.style.width = pct.toFixed(1) + "%";
      wrap.appendChild(bar);

      const val = document.createElement("div");
      val.className = "tier-val";
      val.textContent = count + " (" + pct.toFixed(1) + "%)";

      row.appendChild(name);
      row.appendChild(wrap);
      row.appendChild(val);
      el.appendChild(row);
    }
  }

  function renderSessions(sessions) {
    const tbody = document.getElementById("sessionsBody");
    tbody.textContent = "";
    if (!sessions || sessions.length === 0) {
      const tr = document.createElement("tr");
      const td = cell("No active sessions.");
      td.colSpan = 8;
      tr.appendChild(td);
      tbody.appendChild(tr);
      return;
    }
    for (const s of sessions) {
      const tr = document.createElement("tr");
      tr.appendChild(cell(s.id || ""));
      tr.appendChild(cell(s.kind || ""));
      tr.appendChild(cell(String(s.pid || 0)));
      tr.appendChild(cell(s.alive ? "yes" : "no"));
      tr.appendChild(cell(s.started_at || ""));
      tr.appendChild(cell(s.cwd || ""));
      tr.appendChild(cell(s.command || ""));
      const act = document.createElement("td");
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "kill";
      btn.textContent = "Kill";
      btn.addEventListener("click", async () => {
        btn.disabled = true;
        try {
          const resp = await fetch("/api/sessions/kill", {
            method: "POST",
            headers: {
              "Content-Type": "application/json",
              "X-GoFastsh-Token": TOKEN
            },
            body: JSON.stringify({ id: s.id })
          });
          if (!resp.ok) {
            const err = await resp.json().catch(() => ({}));
            alert("Kill failed: " + (err.error || resp.status));
          }
        } finally {
          refresh();
        }
      });
      act.appendChild(btn);
      tr.appendChild(act);
      tbody.appendChild(tr);
    }
  }

  function renderEvents(events) {
    const tbody = document.getElementById("eventsBody");
    tbody.textContent = "";
    if (!events || events.length === 0) {
      const tr = document.createElement("tr");
      const td = cell("No recent events.");
      td.colSpan = 7;
      tr.appendChild(td);
      tbody.appendChild(tr);
      return;
    }
    for (const ev of events) {
      const tr = document.createElement("tr");
      tr.appendChild(cell(ev.ts || ""));
      tr.appendChild(cell(ev.verb || ""));
      tr.appendChild(cell(ev.tier || ""));
      tr.appendChild(cell((ev.duration_ms || 0).toFixed(2) + " ms"));
      tr.appendChild(cell(String(ev.exit_code)));
      const flags = [];
      if (ev.cache_hit) flags.push("cache");
      if (ev.fallback) flags.push("fallback");
      if (ev.detached) flags.push("detached");
      tr.appendChild(cell(flags.join(", ") || "-"));
      tr.appendChild(cell(fmtBytes(ev.bytes_saved || 0)));
      tbody.appendChild(tr);
    }
  }

  async function refresh() {
    try {
      const [statsRes, sessRes] = await Promise.all([
        fetch("/api/stats"),
        fetch("/api/sessions")
      ]);
      if (statsRes.ok) {
        const st = await statsRes.json();
        document.getElementById("mTotal").textContent = String(st.total_commands || 0);
        document.getElementById("mAvg").textContent = "avg " + (st.avg_duration_ms || 0).toFixed(2) + " ms";
        document.getElementById("mCache").textContent = ((st.cache_hit_rate || 0) * 100).toFixed(1) + "%";
        document.getElementById("mCacheCount").textContent = (st.cache_hits || 0) + " hits";
        document.getElementById("mFallback").textContent = ((st.fallback_rate || 0) * 100).toFixed(1) + "%";
        document.getElementById("mFallbackCount").textContent = (st.fallbacks || 0) + " fallbacks";
        document.getElementById("mDetached").textContent = String(st.detached_stalls || 0);
        document.getElementById("mBytes").textContent = fmtBytes(st.total_bytes_saved || 0);
        document.getElementById("mTime").textContent = (st.est_time_saved_sec || 0).toFixed(2) + " s";
        renderTiers(st.total_commands || 0, st.tier_counts);
        renderEvents(st.recent_events);
      }
      if (sessRes.ok) {
        const se = await sessRes.json();
        renderSessions(se.sessions);
      }
    } catch (_) {
      // Ignore transient refresh errors when shutting down.
    }
  }

  document.getElementById("refreshBtn").addEventListener("click", refresh);
  refresh();
  setInterval(refresh, 2000);
})();
</script>
</body>
</html>
`
