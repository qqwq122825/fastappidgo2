package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"concurrentgo/internal/hostlimits"
)

func (s *Server) prepareVerificationRequest(req *Request, total int) error {
	req.Mode = AccountVerificationMode
	if req.ProxyAPIURL == "" {
		req.ProxyAPIURL = s.proxySource()
	}
	if req.Concurrency == 0 {
		req.Concurrency = 100
	}
	// Validate the operator's requested ceiling before adapting it to the
	// imported row count. Otherwise a value above MaxConcurrency could be
	// hidden by a one-row import and accidentally accepted.
	if req.Concurrency < 1 || req.Concurrency > MaxConcurrency {
		return fmt.Errorf("accounts 至少 1 条且不设条数上限；concurrency 1..4000，实际并发自动取设置值与账号数的较小值；timeout_seconds 1..120；max_attempts 1..5；device_max_uses 0..100000；header_max_uses 1..100000；proxy_ttl_seconds 1..3600；register_workers 0 表示自动限制为最多 16 路")
	}
	if total > 0 {
		req.Total = total
		req.Concurrency = min(req.Concurrency, total)
	}
	if req.TimeoutSeconds == 0 {
		req.TimeoutSeconds = 10
	}
	if req.MaxAttempts == 0 {
		req.MaxAttempts = 3
	}
	if req.HeaderMaxUses == 0 {
		req.HeaderMaxUses = 100
	}
	if req.ProxyTTLSeconds == 0 {
		req.ProxyTTLSeconds = 60
	}
	if req.TimeoutSeconds < 1 || req.TimeoutSeconds > 120 || req.MaxAttempts < 1 || req.MaxAttempts > 5 || req.DeviceMaxUses < 0 || req.DeviceMaxUses > 100000 || req.HeaderMaxUses < 1 || req.HeaderMaxUses > 100000 || req.ProxyTTLSeconds < 1 || req.ProxyTTLSeconds > 3600 || req.RegisterWorkers < 0 {
		return fmt.Errorf("accounts 至少 1 条且不设条数上限；concurrency 1..4000，实际并发自动取设置值与账号数的较小值；timeout_seconds 1..120；max_attempts 1..5；device_max_uses 0..100000；header_max_uses 1..100000；proxy_ttl_seconds 1..3600；register_workers 0 表示自动限制为最多 16 路")
	}
	if total == 0 && req.RegisterWorkers > req.Concurrency {
		return fmt.Errorf("register_workers 不能大于 concurrency")
	}
	if total > 0 && req.RegisterWorkers > req.Concurrency {
		req.RegisterWorkers = req.Concurrency
	}
	if !validURL(req.ProxyAPIURL, "http", "https") {
		return fmt.Errorf("账号验证模式需要有效的 HTTP(S) 代理领取接口")
	}
	if err := hostlimits.Check(req.Concurrency); err != nil {
		return err
	}
	req.deviceRoot = s.cfg.DeviceRoot
	req.verificationMock = s.cfg.VerificationMock
	return nil
}

func (s *Server) createVerificationImport(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		respond(w, 415, map[string]string{"error": "需要 application/json"})
		return
	}
	var req Request
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		respond(w, 400, map[string]string{"error": "任务配置 JSON 无效或过大"})
		return
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		respond(w, 400, map[string]string{"error": "只允许一个 JSON 对象"})
		return
	}
	if len(req.Accounts) > 0 {
		respond(w, 400, map[string]string{"error": "流式任务配置不能包含 accounts，请随后上传文本正文"})
		return
	}
	if err := s.prepareVerificationRequest(&req, 0); err != nil {
		respond(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if s.verificationQueueErr != nil || s.verificationQueue == nil {
		respond(w, 500, map[string]string{"error": "无法打开账号任务数据库"})
		return
	}
	var savedReader io.ReadCloser
	if req.SavedAccountFileID != "" {
		file, _, err := s.readSavedAccountFile(req.SavedAccountFileID)
		if err != nil {
			respond(w, 400, map[string]string{"error": savedAccountFileError(err).Error()})
			return
		}
		savedReader = file
		defer savedReader.Close()
	}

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
			respond(w, 409, map[string]string{"error": "设备池正在初始化，请等待完成后再导入账号"})
			return
		}
	}
	for _, existing := range s.runs {
		select {
		case <-existing.done:
		default:
			s.mu.Unlock()
			respond(w, 409, map[string]string{"error": "已有任务运行或导入中"})
			return
		}
	}
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		s.mu.Unlock()
		respond(w, 500, map[string]string{"error": "生成任务标识失败"})
		return
	}
	id := hex.EncodeToString(b)
	ctx, cancel := context.WithCancel(context.Background())
	if err := s.verificationQueue.createJob(id, req, "importing"); err != nil {
		s.mu.Unlock()
		cancel()
		respond(w, 500, map[string]string{"error": "无法创建数据库导入任务"})
		return
	}
	run := &Run{
		state:  Snapshot{Mode: AccountVerificationMode, VerificationStatus: make(map[string]int), ID: id, Status: "importing", Phase: "importing_accounts", Concurrency: req.Concurrency, StartedAt: time.Now(), ResultFile: s.verificationQueue.path, UploadURL: "/api/verification-jobs/" + id + "/accounts"},
		cancel: cancel, done: make(chan struct{}), queue: s.verificationQueue, request: req, ctx: ctx,
	}
	s.runs[id] = run
	s.order = append(s.order, id)
	for len(s.order) > 3 {
		delete(s.runs, s.order[0])
		s.order = s.order[1:]
	}
	s.mu.Unlock()
	if savedReader != nil {
		total, err := run.queue.importReader(ctx, id, savedReader)
		if err != nil {
			run.queue.clearTasks(id)
			respond(w, 400, map[string]string{"error": "保存的账号文件无法导入：" + err.Error()})
			return
		}
		if err := s.activateVerificationImport(run, req, total); err != nil {
			run.queue.clearTasks(id)
			respond(w, 400, map[string]string{"error": err.Error()})
			return
		}
		respond(w, http.StatusAccepted, run.snapshot())
		return
	}
	respond(w, http.StatusCreated, run.snapshot())
}

func (s *Server) activateVerificationImport(run *Run, req Request, total int) error {
	if err := s.prepareVerificationRequest(&req, total); err != nil {
		return err
	}
	if err := run.queue.activateJob(run.state.ID, req, total); err != nil {
		return fmt.Errorf("无法激活数据库任务")
	}
	run.mu.Lock()
	run.request = req
	run.started = true
	run.state.Status = "running"
	run.state.Phase = "fetching_proxies"
	run.state.Total = total
	run.state.Concurrency = req.Concurrency
	run.state.StartedAt = time.Now()
	run.state.UploadURL = ""
	run.mu.Unlock()
	go run.execute(run.ctx, req)
	return nil
}

func (s *Server) uploadVerificationAccounts(w http.ResponseWriter, r *http.Request) {
	contentType := strings.ToLower(r.Header.Get("Content-Type"))
	if !strings.HasPrefix(contentType, "text/plain") && !strings.HasPrefix(contentType, "application/octet-stream") {
		respond(w, 415, map[string]string{"error": "账号上传需要 text/plain"})
		return
	}
	run := s.lookup(r.PathValue("id"))
	if run == nil || run.queue == nil {
		respond(w, 404, map[string]string{"error": "导入任务不存在"})
		return
	}
	run.mu.Lock()
	if run.state.Status != "importing" || run.started {
		run.mu.Unlock()
		respond(w, 409, map[string]string{"error": "任务不在等待导入状态"})
		return
	}
	ctx := run.ctx
	req := run.request
	runID := run.state.ID
	run.mu.Unlock()

	pending, err := s.beginSavedAccountFile(decodedUploadFilename(r))
	if err != nil {
		respond(w, 500, map[string]string{"error": "无法创建服务器账号文件"})
		return
	}
	total, err := run.queue.importReader(ctx, runID, copySavedAccountUpload(pending.file, r.Body))
	if err != nil {
		pending.abort()
		respond(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if _, err := s.finishSavedAccountFile(pending, total); err != nil {
		run.queue.clearTasks(runID)
		respond(w, 500, map[string]string{"error": "账号已校验但无法保存到服务器"})
		return
	}
	if err := s.activateVerificationImport(run, req, total); err != nil {
		run.queue.clearTasks(runID)
		respond(w, 400, map[string]string{"error": err.Error()})
		return
	}
	respond(w, http.StatusAccepted, run.snapshot())
}
