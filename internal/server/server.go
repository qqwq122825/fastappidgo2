package server

import (
	"context"
	"embed"
	"path/filepath"
	"sync"
)

//go:embed web/*
var assets embed.FS

type Server struct {
	cfg                Config
	settingsMu         sync.RWMutex
	savedProxyAPIURL   string
	proxySettingsError string
	mu                 sync.Mutex
	runs               map[string]*Run
	order              []string
	deviceBuild        *deviceBuild
	stopping           bool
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
	return s
}

func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.stopping = true
	runs := make([]*Run, 0, len(s.runs))
	for _, r := range s.runs {
		r.cancel()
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
	return nil
}
