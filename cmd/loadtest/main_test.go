package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func validOptions() options {
	return options{server: "http://127.0.0.1:8080", proxyAPI: "http://127.0.0.1:19090/proxies", target: "http://127.0.0.1:19090/target", total: 10, concurrency: 10, proxyCount: 2, requirePeak: 10, requireRequesting: 10, timeout: time.Second, poll: 10 * time.Millisecond, taskTimeout: 5, maxAttempts: 1}
}

func TestOptionsValidation(t *testing.T) {
	if err := validOptions().validate(); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		change func(*options)
	}{
		{"empty provider", func(o *options) { o.proxyAPI = "" }},
		{"unsafe scheme", func(o *options) { o.target = "file:///etc/passwd" }},
		{"server path", func(o *options) { o.server = "http://localhost/api" }},
		{"too many tasks", func(o *options) { o.total = 10001 }},
		{"too much concurrency", func(o *options) { o.concurrency = 2001 }},
		{"empty proxy pool", func(o *options) { o.proxyCount = 0 }},
		{"oversized proxy pool", func(o *options) { o.proxyCount = 2001 }},
		{"peak impossible", func(o *options) { o.requirePeak = 11 }},
		{"requesting impossible", func(o *options) { o.requireRequesting = 11 }},
		{"zero timeout", func(o *options) { o.timeout = 0 }},
		{"busy polling", func(o *options) { o.poll = time.Nanosecond }},
		{"attempts", func(o *options) { o.maxAttempts = 0 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := validOptions()
			tt.change(&o)
			if err := o.validate(); err == nil {
				t.Fatal("expected configuration error")
			}
		})
	}
}

func TestExecuteSuccess(t *testing.T) {
	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && r.URL.Path == "/api/runs" {
			var req runRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			if req.Total != 10 || req.ProxyCount != 2 || req.ProxyAPIURL == "" {
				t.Errorf("request=%+v", req)
			}
			_ = json.NewEncoder(w).Encode(runSnapshot{ID: "test", Status: "running"})
			return
		}
		if r.Method != http.MethodGet || r.URL.Path != "/api/runs/test" {
			http.Error(w, "unexpected request", 404)
			return
		}
		s := runSnapshot{ID: "test", Status: "running", Total: 10, Concurrency: 10, Active: 10, PeakActive: 10, Requesting: 10, PeakRequesting: 10, Resources: json.RawMessage(`{"cpu_avg_percent":12.5,"cpu_peak_percent":32,"future_field":{"kept":true}}`), PrefetchMS: json.RawMessage(`12.345`), ExecutionMS: json.RawMessage(`3021.125`), StartSpreadMS: json.RawMessage(`0.123`), FirstWaveSize: json.RawMessage(`10`)}
		if polls.Add(1) > 1 {
			s.Status = "completed"
			s.Active = 0
			s.Requesting = 0
			s.Completed = 10
			s.Succeeded = 10
		}
		_ = json.NewEncoder(w).Encode(s)
	}))
	defer srv.Close()
	o := validOptions()
	o.server = srv.URL
	o.proxyAPI = "http://127.0.0.1:19090/proxies?app_key=VERY_SECRET&num=1000"
	r := execute(context.Background(), o, io.Discard)
	data, _ := json.Marshal(r)
	if string(r.Run.PrefetchMS) != "12.345" || string(r.Run.ExecutionMS) != "3021.125" || string(r.Run.StartSpreadMS) != "0.123" || string(r.Run.FirstWaveSize) != "10" {
		t.Fatalf("timing fields not preserved: %+v", r.Run)
	}
	if string(r.Run.Resources) != `{"cpu_avg_percent":12.5,"cpu_peak_percent":32,"future_field":{"kept":true}}` {
		t.Fatalf("resources not preserved: %s", r.Run.Resources)
	}
	if strings.Contains(string(data), "VERY_SECRET") || strings.Contains(string(data), "app_key") || r.Request.ProxyAPIURL != "[REDACTED]" {
		t.Fatal("provider credentials leaked into report")
	}
	if !r.Success || r.Error != "" || r.ObservedPeak != 10 || r.ObservedRequesting != 10 || r.Polls != 2 || r.DurationSeconds <= 0 {
		t.Fatalf("report=%+v", r)
	}
}

func TestExecuteDoesNotConfuseWorkersWithConnections(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			io.WriteString(w, `{"id":"test","status":"running"}`)
			return
		}
		io.WriteString(w, `{"id":"test","status":"completed","total":10,"concurrency":10,"completed":10,"succeeded":10,"peak_active":10,"peak_requesting":2}`)
	}))
	defer srv.Close()
	o := validOptions()
	o.server = srv.URL
	r := execute(context.Background(), o, io.Discard)
	if r.Success || !strings.Contains(r.Error, "actual HTTP requests 2 below required 10") {
		t.Fatalf("report=%+v", r)
	}
}

func TestExecuteFailureAndTimeout(t *testing.T) {
	t.Run("failed task", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				io.WriteString(w, `{"id":"test","status":"running"}`)
				return
			}
			io.WriteString(w, `{"id":"test","status":"completed","total":10,"concurrency":10,"completed":10,"succeeded":9,"failed":1,"peak_active":10,"peak_requesting":10}`)
		}))
		defer srv.Close()
		o := validOptions()
		o.server = srv.URL
		r := execute(context.Background(), o, io.Discard)
		if r.Success || !strings.Contains(r.Error, "not all tasks succeeded") {
			t.Fatalf("report=%+v", r)
		}
	})
	t.Run("timeout cancels remote", func(t *testing.T) {
		var canceled atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/runs/test/cancel":
				canceled.Store(true)
				io.WriteString(w, `{}`)
			case "/api/runs":
				io.WriteString(w, `{"id":"test","status":"running"}`)
			default:
				io.WriteString(w, `{"id":"test","status":"running","total":10,"concurrency":10}`)
			}
		}))
		defer srv.Close()
		o := validOptions()
		o.server = srv.URL
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		r := execute(ctx, o, io.Discard)
		if r.Success || r.Error == "" || !canceled.Load() {
			t.Fatalf("report=%+v canceled=%v", r, canceled.Load())
		}
	})
}
