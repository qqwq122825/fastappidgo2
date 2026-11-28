package server

import (
	"context"
	"embed"
	"path/filepath"
	"sync"
	"time"
)

//go:embed web/*
var assets embed.FS

type Server struct {
	cfg                  Config
	settingsMu           sync.RWMutex
	savedProxyAPIURL     string
	proxySettingsError   string
	mu                   sync.Mutex
	runs                 map[string]*Run
	order                []string
	deviceBuild          *deviceBuild
	verificationQueue    *verificationQueue
	verificationQueueErr error
	stopping             bool
}

func New(cfg Config) *Server {
	if cfg.DeviceRoot == "" {
		cfg.DeviceRoot = filepath.Join("data", "verification-devices")
	}
	if absolute, err := filepath.Abs(cfg.DeviceRoot); err == nil {
		cfg.DeviceRoot = absolute
	}
	s := &Server{cfg: cfg, runs: make(map[string]*Run)}
	s.loadProxySettings()
	s.verificationQueue, s.verificationQueueErr = openVerificationQueue(cfg.DeviceRoot)
	if s.verificationQueueErr == nil {
		s.restoreVerificationRuns()
	}
	return s
}

func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.stopping = true
	runs := make([]*Run, 0, len(s.runs))
	for _, r := range s.runs {
		r.mu.Lock()
		importing := r.state.Status == "importing" && !r.started
		r.cancel()
		if importing {
			r.state.Status = "canceled"
			r.state.Phase = "finished"
			now := time.Now()
			r.state.FinishedAt = &now
		}
		r.mu.Unlock()
		if importing {
			r.queue.clearTasks(r.state.ID)
			_ = r.queue.finishJob(r.state.ID, "canceled", context.Canceled)
			r.closeDone()
		}
		runs = append(runs, r)
	}
	build := s.deviceBuild
	if build != nil {
		build.cancel()
	}
	s.mu.Unlock()
	for _, r := range runs {
		select {
		case <-r.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if build != nil {
		select {
		case <-build.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if s.verificationQueue != nil {
		return s.verificationQueue.db.Close()
	}
	return nil
}

func (s *Server) restoreVerificationRuns() {
	jobs, err := s.verificationQueue.recentJobs(3)
	if err != nil {
		s.verificationQueueErr = err
		return
	}
	for i := len(jobs) - 1; i >= 0; i-- {
		job := jobs[i]
		if job.Status == "importing" {
			_ = s.verificationQueue.finalizePending(job.ID, "canceled", context.Canceled)
			_ = s.verificationQueue.finishJob(job.ID, "canceled", context.Canceled)
			job.Status = "canceled"
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		active := job.Status == "queued" || job.Status == "running"
		if !active {
			close(done)
		}
		started := job.StartedAt
		if started.IsZero() || started.Unix() <= 0 {
			started = job.CreatedAt
		}
		run := &Run{
			state:  Snapshot{Mode: AccountVerificationMode, VerificationStatus: make(map[string]int), ID: job.ID, Status: job.Status, Phase: "finished", Total: job.Total, Concurrency: job.Request.Concurrency, StartedAt: started, FinishedAt: job.FinishedAt},
			cancel: cancel, done: done, queue: s.verificationQueue, request: job.Request, ctx: ctx, started: active,
		}
		if active {
			run.state.Status = "running"
			run.state.Phase = "registering_devices"
			job.Request.deviceRoot = s.cfg.DeviceRoot
			job.Request.verificationMock = s.cfg.VerificationMock
			job.Request.Total = job.Total
			run.request = job.Request
			_ = s.verificationQueue.recoverJob(job.ID)
			go run.execute(ctx, job.Request)
		}
		s.runs[job.ID] = run
		s.order = append(s.order, job.ID)
	}
}
