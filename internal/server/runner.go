package server

import (
	"context"
	"errors"
	randv2 "math/rand/v2"
	"strings"
	"sync"
	"time"

	"concurrentgo/internal/proxyfetch"
	"concurrentgo/internal/resources"
)

func (r *Run) execute(ctx context.Context, req Request) {
	if req.Mode == AccountVerificationMode {
		r.executeVerification(ctx, req)
		return
	}
	defer close(r.done)
	defer r.cancel()
	// Sampling is process-wide CPU, not a fabricated per-goroutine value.
	sampler := resources.New()
	r.mu.Lock()
	r.state.Resources = sampler.Sample()
	r.mu.Unlock()
	sampleStop := make(chan struct{})
	sampleDone := make(chan struct{})
	go func() {
		defer close(sampleDone)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				v := sampler.Sample()
				r.mu.Lock()
				r.state.Resources = v
				r.mu.Unlock()
			case <-sampleStop:
				return
			}
		}
	}()
	defer func() {
		close(sampleStop)
		<-sampleDone
		v := sampler.Sample()
		r.mu.Lock()
		r.state.Resources = v
		r.mu.Unlock()
	}()
	pool := &proxyPool{}
	unique := make(map[string]struct{})
	for remaining := req.ProxyCount; remaining > 0; {
		amount := min(remaining, 1000)
		remaining -= amount
		r.mu.Lock()
		if !strings.HasPrefix(req.ProxyAPIURL, "socks5") {
			r.state.ProxyFetches++
		}
		r.mu.Unlock()
		c, cancel := context.WithTimeout(ctx, time.Duration(req.TimeoutSeconds)*time.Second)
		issuedAt := time.Now()
		entries, err := proxyfetch.FetchBatch(c, req.ProxyAPIURL, amount)
		cancel()
		if err != nil || ctx.Err() != nil {
			if ctx.Err() != nil {
				err = ctx.Err()
			}
			r.failQueued(err)
			r.finish(ctx)
			return
		}
		pool.entries = append(pool.entries, entries...)
		ttl := time.Duration(req.ProxyTTLSeconds) * time.Second
		expiry := issuedAt.Add(ttl - min(5*time.Second, ttl/10))
		for range entries {
			pool.expiresAt = append(pool.expiresAt, expiry)
		}
		for _, ep := range entries {
			unique[ep.SafeAddress()] = struct{}{}
		}
		r.mu.Lock()
		r.state.ProxyCount = len(pool.entries)
		r.state.UniqueProxyEndpoints = len(unique)
		r.mu.Unlock()
	}
	jobs := make(chan int)
	startGate := make(chan struct{})
	var wg, ready sync.WaitGroup
	for n := 0; n < req.Concurrency; n++ {
		wg.Add(1)
		ready.Add(1)
		go func(first int) {
			defer wg.Done()
			ready.Done()
			<-startGate
			if ctx.Err() != nil {
				return
			}
			r.perform(ctx, req, pool, first)
			for i := range jobs {
				if ctx.Err() != nil {
					return
				}
				r.perform(ctx, req, pool, i)
			}
		}(n)
	}
	ready.Wait()
	r.mu.Lock()
	r.state.Phase = "running"
	r.executionStarted = time.Now()
	r.state.PrefetchMS = time.Since(r.state.StartedAt).Milliseconds()
	r.state.FirstWaveSize = req.Concurrency
	r.mu.Unlock()
	// All workers exist and wait on one release; no serial HTTP dispatch of the first wave.
	close(startGate)
dispatch:
	for i := req.Concurrency; i < req.Total; i++ {
		select {
		case jobs <- i:
		case <-ctx.Done():
			break dispatch
		}
	}
	close(jobs)
	wg.Wait()
	r.failQueued(ctx.Err())
	r.finish(ctx)
}
func (r *Run) failQueued(err error) {
	if err == nil {
		return
	}
	code, msg := safeError(err)
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.state.Tasks {
		t := &r.state.Tasks[i]
		if t.Status != "queued" {
			continue
		}
		t.ErrorCode = code
		t.Error = msg
		t.UpdatedAt = time.Now()
		t.Status = "failed"
		r.state.Completed++
		if code == "canceled" {
			t.Status = "canceled"
			r.state.Canceled++
		} else {
			r.state.Failed++
		}
	}
}
func (r *Run) finish(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.state.Status = "completed"
	if ctx.Err() != nil {
		r.state.Status = "canceled"
	}
	r.state.Phase = "finished"
	now := time.Now()
	r.state.FinishedAt = &now
	if !r.executionStarted.IsZero() {
		r.state.ExecutionMS = now.Sub(r.executionStarted).Milliseconds()
	} else {
		r.state.PrefetchMS = now.Sub(r.state.StartedAt).Milliseconds()
	}
}
func safeError(err error) (string, string) {
	if errors.Is(err, context.Canceled) {
		return "canceled", "请求已取消"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout", "本次尝试超时"
	}
	var e *proxyfetch.Error
	if errors.As(err, &e) {
		return e.Code, e.Message
	}
	return "request_failed", "请求失败（未公开底层敏感信息）"
}
func backoff(ctx context.Context, n int) bool {
	d := time.Duration(150*(1<<min(n-1, 4))+randv2.IntN(150)) * time.Millisecond
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
func (r *Run) perform(ctx context.Context, req Request, pool *proxyPool, i int) {
	r.mu.Lock()
	if i < r.state.FirstWaveSize {
		now := time.Now()
		if r.firstWaveStartedAt.IsZero() {
			r.firstWaveStartedAt = now
		}
		r.state.FirstWaveStarted++
		r.state.StartSpreadMS = float64(now.Sub(r.firstWaveStartedAt).Microseconds()) / 1000
	}

	r.state.Active++
	r.state.PeakActive = max(r.state.PeakActive, r.state.Active)
	r.mu.Unlock()
	defer func() { r.mu.Lock(); r.state.Active--; r.mu.Unlock() }()
	for attempt := 1; attempt <= req.MaxAttempts; attempt++ {
		started := time.Now()
		r.mu.Lock()
		t := &r.state.Tasks[i]
		t.Status = "fetching_proxy"
		t.Attempt = attempt
		t.HTTPStatus = 0
		t.Proxy = ""
		t.Error = ""
		t.ErrorCode = ""
		t.UpdatedAt = started
		r.mu.Unlock()
		aCtx, cancel := context.WithTimeout(ctx, time.Duration(req.TimeoutSeconds)*time.Second)
		ep, leaseExpiry, err := pool.getLease(aCtx)
		visitCtx := aCtx
		var leaseCancel context.CancelFunc
		if !leaseExpiry.IsZero() {
			if deadline, ok := aCtx.Deadline(); !ok || leaseExpiry.Before(deadline) {
				visitCtx, leaseCancel = context.WithDeadline(aCtx, leaseExpiry)
			}
		}
		status := 0
		var timing proxyfetch.Timing
		requesting := false
		if err == nil {
			r.mu.Lock()
			r.state.Tasks[i].Proxy = ep.SafeAddress()
			r.mu.Unlock()
			status, timing, err = proxyfetch.VisitDetailedWithOptions(visitCtx, ep, req.TargetURL, func(stage string) {
				r.mu.Lock()
				defer r.mu.Unlock()
				r.state.Tasks[i].Status = stage
				r.state.Tasks[i].UpdatedAt = time.Now()
				if stage == "requesting" && !requesting {
					requesting = true
					r.state.Requesting++
					r.state.PeakRequesting = max(r.state.PeakRequesting, r.state.Requesting)
				}
			}, proxyfetch.VisitOptions{ResponseMode: proxyfetch.ResponseMode(req.ResponseMode), NetworkDiagnostics: req.NetworkDiagnostics})
		}
		if err != nil && leaseCancel != nil && errors.Is(visitCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			err = &proxyfetch.Error{Code: "proxy_expired", Message: "代理已到租约安全截止时间，请重新领取后测试"}
		}
		if leaseCancel != nil {
			leaseCancel()
		}
		cancel()
		code, msg := "", ""
		if err != nil {
			code, msg = safeError(err)
		}
		elapsed := time.Since(started).Milliseconds()
		terminal := err == nil || attempt == req.MaxAttempts || ctx.Err() != nil || code == "proxy_auth" || code == "tls" || code == "proxy_parse" || code == "proxy_expired"
		r.mu.Lock()
		if requesting {
			r.state.Requesting--
		}
		t = &r.state.Tasks[i]
		t.HTTPStatus = status
		t.LatencyMS = elapsed
		t.Timing = timing
		t.ErrorCode = code
		t.Error = msg
		t.UpdatedAt = time.Now()
		t.Attempts = append(t.Attempts, Attempt{Timing: timing, Attempt: attempt, Proxy: t.Proxy, HTTPStatus: status, LatencyMS: elapsed, Error: msg, ErrorCode: code})
		if terminal {
			r.state.Completed++
			if ctx.Err() != nil {
				t.Status = "canceled"
				t.ErrorCode = "canceled"
				t.Error = "请求已取消"
				r.state.Canceled++
			} else if err == nil {
				t.Status = "succeeded"
				r.state.Succeeded++
			} else {
				t.Status = "failed"
				r.state.Failed++
			}
		} else {
			t.Status = "retrying"
		}
		r.mu.Unlock()
		if terminal {
			return
		}
		if !backoff(ctx, attempt) {
			r.mu.Lock()
			t = &r.state.Tasks[i]
			t.Status = "canceled"
			t.ErrorCode = "canceled"
			t.Error = "请求已取消"
			t.UpdatedAt = time.Now()
			r.state.Completed++
			r.state.Canceled++
			r.mu.Unlock()
			return
		}
	}
}
