package server

import (
	"concurrentgo/internal/hostlimits"
	"concurrentgo/internal/verifier"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { respond(w, 200, map[string]any{"ok": true}) })
	mux.HandleFunc("GET /api/config", func(w http.ResponseWriter, r *http.Request) {
		configured, saved, settingsError := s.proxySettingsStatus()
		respond(w, 200, map[string]any{"max_concurrency": MaxConcurrency, "max_total": MaxTotal, "default_target_url": DefaultTarget, "proxy_configured": configured, "proxy_saved": saved, "proxy_settings_error": settingsError, "verifier_available": true, "verifier_runtime": "go", "fd_limits": hostlimits.Read(), "default_proxy_ttl_seconds": 60, "default_response_mode": DefaultResponseMode})
	})
	mux.HandleFunc("PUT /api/settings/proxy", s.putProxySettings)
	mux.HandleFunc("DELETE /api/settings/proxy", s.deleteProxySettings)
	mux.HandleFunc("GET /api/devices", s.devices)
	mux.HandleFunc("DELETE /api/devices", s.clearDevices)
	mux.HandleFunc("POST /api/devices/build", s.startDeviceBuild)
	mux.HandleFunc("POST /api/runs", s.create)
	mux.HandleFunc("POST /api/verification-jobs", s.createVerificationImport)
	mux.HandleFunc("PUT /api/verification-jobs/{id}/accounts", s.uploadVerificationAccounts)
	mux.HandleFunc("GET /api/account-files", s.accountFiles)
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

func (s *Server) devices(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var completedBuild *deviceBuildSnapshot
	if build := s.deviceBuild; build != nil {
		select {
		case <-build.done:
			value := build.snapshot()
			completedBuild = &value
		default:
			respond(w, 200, build.snapshot())
			return
		}
	}
	for i := len(s.order) - 1; i >= 0; i-- {
		if run := s.runs[s.order[i]]; run != nil {
			select {
			case <-run.done:
				continue
			default:
			}
			v := run.snapshot()
			if v.Mode == AccountVerificationMode {
				respond(w, 200, map[string]any{"available": v.DeviceAvailable, "idle": v.DeviceIdle, "registered": v.DeviceRegistered, "in_use": v.DeviceInUse, "registering": v.DeviceRegistering, "retired": v.DeviceRetired, "register_errors": v.RegisterErrors, "source": "active_run"})
				return
			}
		}
	}
	if completedBuild != nil {
		s.deviceBuild = nil
		respond(w, 200, *completedBuild)
		return
	}
	v, err := verifier.Inspect(verifier.Config{Root: s.cfg.DeviceRoot, Origin: verifier.DefaultOrigin})
	if err != nil {
		respond(w, 500, map[string]string{"error": "无法读取设备库存"})
		return
	}
	respond(w, 200, map[string]any{"available": v.Available, "idle": v.Idle, "registered": v.Registered, "in_use": 0, "registering": 0, "retired": v.Retired, "register_errors": 0, "source": "persistent_store"})
}

func (s *Server) clearDevices(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		respond(w, 503, map[string]string{"error": "服务正在退出"})
		return
	}
	if build := s.deviceBuild; build != nil {
		select {
		case <-build.done:
			s.deviceBuild = nil
		default:
			respond(w, 409, map[string]string{"error": "设备池正在初始化，无法清空设备"})
			return
		}
	}
	for _, run := range s.runs {
		select {
		case <-run.done:
			continue
		default:
			respond(w, 409, map[string]string{"error": "已有任务运行中，无法清空设备"})
			return
		}
	}
	before, err := verifier.ClearPersistentDevices(verifier.Config{Root: s.cfg.DeviceRoot, Origin: verifier.DefaultOrigin})
	if err != nil {
		respond(w, 500, map[string]string{"error": "无法清空设备库存"})
		return
	}
	respond(w, 200, map[string]any{"cleared": before.Registered, "available": 0, "idle": 0, "registered": 0, "in_use": 0, "registering": 0, "retired": 0, "register_errors": 0, "source": "persistent_store"})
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
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 24<<20))
	d.DisallowUnknownFields()
	if e := d.Decode(&req); e != nil {
		respond(w, 400, map[string]string{"error": "请求 JSON 无效或过大"})
		return
	}
	if e := d.Decode(new(any)); e != io.EOF {
		respond(w, 400, map[string]string{"error": "只允许一个 JSON 对象"})
		return
	}
	if req.Mode == "" {
		req.Mode = ProxyTestMode
	}
	if req.Mode != ProxyTestMode && req.Mode != AccountVerificationMode {
		respond(w, 400, map[string]string{"error": "mode 必须为 proxy_test 或 account_verification"})
		return
	}
	if req.ProxyAPIURL == "" {
		req.ProxyAPIURL = s.proxySource()
	}
	if req.Mode == AccountVerificationMode {
		accounts, _, err := validateAccounts(req.Accounts)
		if err != nil {
			respond(w, 400, map[string]string{"error": err.Error()})
			return
		}
		req.Accounts = accounts
		if err := s.prepareVerificationRequest(&req, len(accounts)); err != nil {
			respond(w, 400, map[string]string{"error": err.Error()})
			return
		}
		s.createRun(w, req)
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
	s.createRun(w, req)
}

func (s *Server) createRun(w http.ResponseWriter, req Request) {
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		respond(w, 503, map[string]string{"error": "服务正在退出"})
		return
	}
	if build := s.deviceBuild; build != nil {
		select {
		case <-build.done:
			s.deviceBuild = nil
		default:
			s.mu.Unlock()
			respond(w, 409, map[string]string{"error": "设备池正在初始化，请等待完成后再启动任务"})
			return
		}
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
	phase := "prefetching"
	if req.Mode == AccountVerificationMode {
		phase = "registering_devices"
	}
	runID := hex.EncodeToString(b)
	run := &Run{state: Snapshot{Mode: req.Mode, VerificationStatus: make(map[string]int), NetworkDiagnostics: req.NetworkDiagnostics, ResponseMode: req.ResponseMode, ID: runID, Status: "running", Phase: phase, Total: req.Total, Concurrency: req.Concurrency, StartedAt: time.Now()}, cancel: cancel, done: make(chan struct{}), verificationQueue: make(map[string][]int), request: req, ctx: ctx, started: true}
	if req.Mode == AccountVerificationMode {
		if s.verificationQueueErr != nil || s.verificationQueue == nil {
			s.mu.Unlock()
			cancel()
			respond(w, 500, map[string]string{"error": "无法打开账号任务数据库"})
			return
		}
		if err := s.verificationQueue.createJob(runID, req, "importing"); err != nil {
			s.mu.Unlock()
			cancel()
			respond(w, 500, map[string]string{"error": "无法创建数据库任务"})
			return
		}
		total, err := s.verificationQueue.importAccounts(ctx, runID, req.Accounts)
		if err != nil {
			s.verificationQueue.deleteJob(runID)
			s.mu.Unlock()
			cancel()
			respond(w, 400, map[string]string{"error": err.Error()})
			return
		}
		req.Accounts = nil
		req.Total = total
		run.request = req
		run.queue = s.verificationQueue
		run.state.ResultFile = s.verificationQueue.path
		if err := s.verificationQueue.activateJob(runID, req, total); err != nil {
			s.verificationQueue.deleteJob(runID)
			s.mu.Unlock()
			cancel()
			respond(w, 500, map[string]string{"error": "无法激活数据库任务"})
			return
		}
	} else {
		run.state.Tasks = make([]Task, req.Total)
		for i := range run.state.Tasks {
			run.state.Tasks[i] = Task{ID: i + 1, Status: "queued", UpdatedAt: time.Now()}
		}
	}
	s.runs[run.state.ID] = run
	s.order = append(s.order, run.state.ID)
	for len(s.order) > 3 {
		delete(s.runs, s.order[0])
		s.order = s.order[1:]
	}
	s.mu.Unlock()
	initial := run.snapshot()
	go run.execute(ctx, run.request)
	respond(w, 202, initial)
}

func (s *Server) lookup(id string) *Run { s.mu.Lock(); defer s.mu.Unlock(); return s.runs[id] }
func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	run := s.lookup(r.PathValue("id"))
	if run == nil {
		respond(w, 404, map[string]string{"error": "测试不存在或已过期"})
		return
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	respond(w, 200, run.snapshotPage(offset, limit, r.URL.Query().Get("filter"), r.URL.Query().Get("verdict")))
}
func (s *Server) cancel(w http.ResponseWriter, r *http.Request) {
	run := s.lookup(r.PathValue("id"))
	if run == nil {
		respond(w, 404, map[string]string{"error": "测试不存在或已过期"})
		return
	}
	run.mu.Lock()
	importing := run.state.Status == "importing" && !run.started
	if importing {
		run.cancel()
		run.state.Status = "canceled"
		run.state.Phase = "finished"
		now := time.Now()
		run.state.FinishedAt = &now
	}
	run.mu.Unlock()
	if importing {
		run.queue.clearTasks(run.state.ID)
		_ = run.queue.finishJob(run.state.ID, "canceled", context.Canceled)
		run.closeDone()
	} else {
		run.cancel()
	}
	respond(w, 202, map[string]string{"status": "canceling"})
}
