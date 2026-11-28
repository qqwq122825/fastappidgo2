package server

import (
	"concurrentgo/internal/hostlimits"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
	"time"
)

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { respond(w, 200, map[string]any{"ok": true}) })
	mux.HandleFunc("GET /api/config", func(w http.ResponseWriter, r *http.Request) {
		respond(w, 200, map[string]any{"max_concurrency": MaxConcurrency, "max_total": MaxTotal, "default_target_url": DefaultTarget, "proxy_configured": s.cfg.ProxyAPIURL != "", "fd_limits": hostlimits.Read(), "default_proxy_ttl_seconds": 60, "default_response_mode": DefaultResponseMode})
	})
	mux.HandleFunc("POST /api/runs", s.create)
	mux.HandleFunc("GET /api/runs/{id}", s.get)
	mux.HandleFunc("POST /api/runs/{id}/cancel", s.cancel)
	sub, _ := fs.Sub(assets, "web")
	mux.Handle("GET /", http.FileServer(http.FS(sub)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		// This is a local operator tool. No permissive CORS or remote browser mutations.
		if r.Method != "GET" && r.Method != "HEAD" {
			if origin := r.Header.Get("Origin"); origin != "" {
				u, e := url.Parse(origin)
				if e != nil || (u.Scheme != "http" && u.Scheme != "https") || !strings.EqualFold(u.Host, r.Host) {
					respond(w, 403, map[string]string{"error": "拒绝跨站请求"})
					return
				}
			}
		}
		mux.ServeHTTP(w, r)
	})
}
func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func validURL(raw string, schemes ...string) bool {
	u, e := url.Parse(raw)
	if e != nil || u.Hostname() == "" || u.Fragment != "" {
		return false
	}
	for _, scheme := range schemes {
		if u.Scheme == scheme {
			return true
		}
	}
	return false
}
func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		respond(w, 415, map[string]string{"error": "需要 application/json"})
		return
	}
	var req Request
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	d.DisallowUnknownFields()
	if e := d.Decode(&req); e != nil {
		respond(w, 400, map[string]string{"error": "请求 JSON 无效或过大"})
		return
	}
	if e := d.Decode(new(any)); e != io.EOF {
		respond(w, 400, map[string]string{"error": "只允许一个 JSON 对象"})
		return
	}
	if req.Total == 0 {
		req.Total = 1000
	}
	if req.Concurrency == 0 {
		req.Concurrency = 1000
	}
	if req.ResponseMode == "" {
		req.ResponseMode = DefaultResponseMode
	}
	if req.ResponseMode != "status_only" && req.ResponseMode != "sample_body" {
		respond(w, 400, map[string]string{"error": "response_mode 必须为 status_only 或 sample_body"})
		return
	}
	if req.TimeoutSeconds == 0 {
		req.TimeoutSeconds = 20
	}
	if req.MaxAttempts == 0 {
		req.MaxAttempts = 3
	}
	if req.TargetURL == "" {
		req.TargetURL = DefaultTarget
	}
	if req.ProxyAPIURL == "" {
		req.ProxyAPIURL = s.cfg.ProxyAPIURL
	}
	if req.ProxyTTLSeconds == 0 {
		req.ProxyTTLSeconds = 60
	}
	if req.ProxyTTLSeconds < 1 || req.ProxyTTLSeconds > 86400 {
		respond(w, 400, map[string]string{"error": "proxy_ttl_seconds 必须为1..86400"})
		return
	}
	if req.ProxyCount == 0 {
		req.ProxyCount = min(req.Total, 1000)
	}
	if req.ProxyCount < 1 || req.ProxyCount > 2000 {
		respond(w, 400, map[string]string{"error": "proxy_count 必须为 1..2000（最多取两批，池中代理可复用）"})
		return
	}
	if req.Total < 1 || req.Total > MaxTotal || req.Concurrency < 1 || req.Concurrency > MaxConcurrency || req.Concurrency > req.Total || req.TimeoutSeconds < 1 || req.TimeoutSeconds > 120 || req.MaxAttempts < 1 || req.MaxAttempts > 5 {
		respond(w, 400, map[string]string{"error": "total 1..10000；concurrency 1..2000 且不大于 total；timeout_seconds 1..120；max_attempts 1..5"})
		return
	}
	if !validURL(req.ProxyAPIURL, "http", "https", "socks5", "socks5h") {
		respond(w, 400, map[string]string{"error": "请配置有效的取代理 HTTP(S) 地址或 SOCKS5 地址"})
		return
	}
	if !validURL(req.TargetURL, "http", "https") {
		respond(w, 400, map[string]string{"error": "目标必须是有效的 HTTP(S) URL"})
		return
	}
	target, _ := url.Parse(req.TargetURL)
	if target.User != nil {
		respond(w, 400, map[string]string{"error": "目标地址不允许包含账号密码"})
		return
	}
	if err := hostlimits.Check(req.Concurrency); err != nil {
		respond(w, 503, map[string]string{"error": err.Error()})
		return
	}
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		respond(w, 503, map[string]string{"error": "服务正在退出"})
		return
	}
	for _, run := range s.runs {
		select {
		case <-run.done:
		default:
			s.mu.Unlock()
			respond(w, 409, map[string]string{"error": "已有测试运行中，请先取消或等待完成"})
			return
		}
	}
	b := make([]byte, 12)
	if _, e := rand.Read(b); e != nil {
		s.mu.Unlock()
		respond(w, 500, map[string]string{"error": "生成任务标识失败"})
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	run := &Run{state: Snapshot{NetworkDiagnostics: req.NetworkDiagnostics, ResponseMode: req.ResponseMode, ID: hex.EncodeToString(b), Status: "running", Phase: "prefetching", Total: req.Total, Concurrency: req.Concurrency, StartedAt: time.Now(), Tasks: make([]Task, req.Total)}, cancel: cancel, done: make(chan struct{})}
	for i := range run.state.Tasks {
		run.state.Tasks[i] = Task{ID: i + 1, Status: "queued", UpdatedAt: time.Now()}
	}
	s.runs[run.state.ID] = run
	s.order = append(s.order, run.state.ID)
	for len(s.order) > 3 {
		delete(s.runs, s.order[0])
		s.order = s.order[1:]
	}
	s.mu.Unlock()
	initial := run.snapshot()
	go run.execute(ctx, req)
	respond(w, 202, initial)
}

func (s *Server) lookup(id string) *Run { s.mu.Lock(); defer s.mu.Unlock(); return s.runs[id] }
func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	run := s.lookup(r.PathValue("id"))
	if run == nil {
		respond(w, 404, map[string]string{"error": "测试不存在或已过期"})
		return
	}
	respond(w, 200, run.snapshot())
}
func (s *Server) cancel(w http.ResponseWriter, r *http.Request) {
	run := s.lookup(r.PathValue("id"))
	if run == nil {
		respond(w, 404, map[string]string{"error": "测试不存在或已过期"})
		return
	}
	run.cancel()
	respond(w, 202, map[string]string{"status": "canceling"})
}
