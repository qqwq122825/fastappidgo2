package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"concurrentgo/internal/hostlimits"
	"concurrentgo/internal/proxyfetch"
	"concurrentgo/internal/verifier"
)

type deviceBuildRequest struct {
	Target          int    `json:"target"`
	RegisterWorkers int    `json:"register_workers"`
	ProxyAPIURL     string `json:"proxy_api_url"`
	TimeoutSeconds  int    `json:"timeout_seconds"`
	MaxAttempts     int    `json:"max_attempts"`
	ProxyTTLSeconds int    `json:"proxy_ttl_seconds"`
	AnisetteProxy   bool   `json:"anisette_proxy"`
}

type deviceBuildSnapshot struct {
	Source         string     `json:"source"`
	BuildStatus    string     `json:"build_status"`
	Target         int        `json:"target"`
	Completed      int        `json:"completed"`
	Failed         int        `json:"failed"`
	Workers        int        `json:"workers"`
	Available      int        `json:"available"`
	Idle           int        `json:"idle"`
	Registered     int        `json:"registered"`
	InUse          int        `json:"in_use"`
	Registering    int        `json:"registering"`
	Retired        int        `json:"retired"`
	RegisterErrors int        `json:"register_errors"`
	Message        string     `json:"message"`
	StartedAt      time.Time  `json:"started_at"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
}

type deviceBuild struct {
	mu     sync.Mutex
	state  deviceBuildSnapshot
	cancel context.CancelFunc
	done   chan struct{}
}

func (b *deviceBuild) snapshot() deviceBuildSnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

func (b *deviceBuild) updatePool(pool *verifier.Pool) {
	v := pool.Snapshot()
	b.mu.Lock()
	b.state.Available = v.Available
	b.state.Idle = v.Idle
	b.state.Registered = v.Registered
	b.state.InUse = v.InUse
	b.state.Registering = v.Registering
	b.state.Retired = v.Retired
	b.state.RegisterErrors = v.RegisterErrors
	b.mu.Unlock()
}

func (s *Server) startDeviceBuild(w http.ResponseWriter, r *http.Request) {
	var req deviceBuildRequest
	if !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		respond(w, 415, map[string]string{"error": "需要 application/json"})
		return
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		respond(w, 400, map[string]string{"error": "请求 JSON 无效或过大"})
		return
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		respond(w, 400, map[string]string{"error": "只允许一个 JSON 对象"})
		return
	}
	if req.TimeoutSeconds == 0 {
		req.TimeoutSeconds = 30
	}
	if req.MaxAttempts == 0 {
		req.MaxAttempts = 3
	}
	if req.ProxyTTLSeconds == 0 {
		req.ProxyTTLSeconds = 60
	}
	// Standalone initialization also derives concurrency from the requested
	// gap; there is no operator-maintained registration-worker setting.
	req.RegisterWorkers = min(req.Target, MaxConcurrency)
	if req.ProxyAPIURL == "" {
		req.ProxyAPIURL = s.proxySource()
	}
	if req.Target < 1 || req.Target > 10_000_000 || req.RegisterWorkers < 1 || req.RegisterWorkers > min(req.Target, MaxConcurrency) || req.TimeoutSeconds < 1 || req.TimeoutSeconds > 120 || req.MaxAttempts < 1 || req.MaxAttempts > 5 || req.ProxyTTLSeconds < 1 || req.ProxyTTLSeconds > 3600 {
		respond(w, 400, map[string]string{"error": "target 1..10000000；timeout_seconds 1..120；max_attempts 1..5；proxy_ttl_seconds 1..3600"})
		return
	}
	if req.AnisetteProxy && !validURL(req.ProxyAPIURL, "http", "https") {
		respond(w, 400, map[string]string{"error": "设备注册走代理时需要有效的 HTTP(S) 代理领取接口"})
		return
	}
	if err := hostlimits.Check(req.RegisterWorkers); err != nil {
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
			respond(w, 409, map[string]string{"error": "已有任务运行中，无法初始化设备池"})
			return
		}
	}
	if current := s.deviceBuild; current != nil {
		select {
		case <-current.done:
		default:
			s.mu.Unlock()
			respond(w, 409, map[string]string{"error": "设备池正在初始化"})
			return
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	build := &deviceBuild{
		cancel: cancel,
		done:   make(chan struct{}),
		state: deviceBuildSnapshot{
			Source: "device_build", BuildStatus: "running", Target: req.Target,
			Workers: req.RegisterWorkers, Message: "正在准备设备池", StartedAt: time.Now(),
		},
	}
	s.deviceBuild = build
	s.mu.Unlock()
	go s.executeDeviceBuild(ctx, build, req)
	respond(w, 202, build.snapshot())
}

func (s *Server) executeDeviceBuild(ctx context.Context, build *deviceBuild, req deviceBuildRequest) {
	defer close(build.done)
	defer build.cancel()
	pool, err := verifier.NewPool(verifier.Config{
		Root: s.cfg.DeviceRoot, Origin: verifier.DefaultOrigin, Capacity: req.Target,
		Timeout: time.Duration(req.TimeoutSeconds) * time.Second, Mock: s.cfg.VerificationMock,
	})
	if err != nil {
		build.finish("failed", "无法创建设备池", err)
		return
	}
	defer pool.Close()
	build.updatePool(pool)
	initial := pool.Snapshot()
	missing := max(0, req.Target-initial.Registered)
	build.mu.Lock()
	build.state.Completed = min(initial.Registered, req.Target)
	build.state.Workers = min(req.RegisterWorkers, missing)
	build.mu.Unlock()
	if missing == 0 {
		build.finish("completed", "设备池已达到目标数量", nil)
		return
	}

	var proxies *verificationProxyPool
	if req.AnisetteProxy {
		proxyTarget := min(1000, min(req.RegisterWorkers, missing))
		proxies, err = newVerificationProxyPool(ctx, req.ProxyAPIURL, proxyTarget, proxyTarget, min(2000, proxyTarget*2), time.Duration(req.ProxyTTLSeconds)*time.Second, nil)
		if err != nil {
			build.finish("failed", "无法提取设备注册代理", err)
			return
		}
	}

	jobs := make(chan struct{})
	var workers sync.WaitGroup
	workerCount := min(req.RegisterWorkers, missing)
	for range workerCount {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for range jobs {
				if ctx.Err() != nil {
					return
				}
				var lease *verifier.Lease
				var jobErr error
				for attempt := 1; attempt <= req.MaxAttempts; attempt++ {
					var proxyLease *verificationProxyLease
					var endpoint *proxyfetch.Endpoint
					if proxies != nil {
						proxyLease, jobErr = proxies.Acquire(ctx)
						if jobErr == nil {
							endpoint = proxyLease.Endpoint()
						}
					}
					if jobErr == nil {
						lease, jobErr = pool.Register(ctx, endpoint)
					}
					if proxyLease != nil {
						proxyLease.Close()
					}
					build.updatePool(pool)
					if jobErr == nil || ctx.Err() != nil {
						break
					}
				}
				build.mu.Lock()
				if lease == nil {
					build.state.Failed++
				} else {
					build.state.Completed++
				}
				build.state.Message = "正在补足设备池"
				build.mu.Unlock()
				if lease != nil {
					lease.Close()
				}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for range missing {
			select {
			case jobs <- struct{}{}:
			case <-ctx.Done():
				return
			}
		}
	}()
	workers.Wait()
	build.updatePool(pool)
	if ctx.Err() != nil {
		build.finish("canceled", "设备池初始化已取消", ctx.Err())
		return
	}
	state := build.snapshot()
	if state.Registered < req.Target {
		build.finish("failed", "设备池未达到目标数量", errors.New("device target not reached"))
		return
	}
	build.finish("completed", "设备池初始化完成", nil)
}

func (b *deviceBuild) finish(status, message string, _ error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	b.state.BuildStatus = status
	b.state.Message = message
	b.state.FinishedAt = &now
}
