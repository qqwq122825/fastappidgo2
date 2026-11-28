package server

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"concurrentgo/internal/proxyfetch"
	"concurrentgo/internal/resources"
	"concurrentgo/internal/verifier"
)

type verifierRow struct {
	Email                   string
	Status                  string
	Kind, Stage             string
	Slot                    int
	Proxy, DeviceID         string
	DeviceUses, DeviceLimit int
	EC                      *int
	Detail                  string
	HTTP                    int
	MS                      float64
	TotalMS                 int64
	Attempts                int
	AttemptHistory          []VerificationAttempt
}

func waitVerificationRegistrationRetry(ctx context.Context, attempt int) bool {
	timer := time.NewTimer(time.Duration(min(max(attempt, 1), 4)) * 250 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (r *Run) executeVerification(ctx context.Context, req Request) {
	defer r.closeDone()
	defer r.cancel()
	sampler := resources.New()
	r.mu.Lock()
	r.state.Resources = sampler.Sample()
	r.mu.Unlock()
	sampleStop, sampleDone := make(chan struct{}), make(chan struct{})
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
	r.mu.Lock()
	r.executionStarted = time.Now()
	r.state.Phase = "fetching_proxies"
	r.mu.Unlock()
	initial := min(1000, max(1, min(req.Concurrency, req.Total)))
	idleTarget := min(1000, max(1, req.Concurrency))
	proxies, err := newVerificationProxyPool(ctx, req.ProxyAPIURL, initial, idleTarget, idleTarget*2, time.Duration(req.ProxyTTLSeconds)*time.Second, func(n int) {
		r.mu.Lock()
		r.state.ProxyFetches += n
		r.mu.Unlock()
	})
	if err != nil {
		r.finishVerification(ctx, fmt.Errorf("fetch proxies: %w", err))
		return
	}
	pool, err := verifier.NewPool(verifier.Config{Root: req.deviceRoot, Origin: verifier.DefaultOrigin, Capacity: req.Concurrency, MaxUses: req.DeviceMaxUses, HeaderMaxUses: req.HeaderMaxUses, HeaderTTL: 5 * time.Minute, Timeout: time.Duration(req.TimeoutSeconds) * time.Second, Mock: req.verificationMock})
	if err != nil {
		r.finishVerification(ctx, fmt.Errorf("create device pool: %w", err))
		return
	}
	defer pool.Close()
	r.mu.Lock()
	runID := r.state.ID
	queue := r.queue
	r.mu.Unlock()
	if queue == nil {
		r.finishVerification(ctx, fmt.Errorf("verification queue unavailable"))
		return
	}
	resultWriter := newVerificationQueueWriter(queue, runID, min(8192, max(1, req.Concurrency*2)))
	r.mu.Lock()
	r.state.ResultFile = queue.path
	r.mu.Unlock()
	r.mu.Lock()
	ps := proxies.Snapshot()
	r.state.ProxyCount = ps.Total
	r.state.UniqueProxyEndpoints = ps.Unique
	r.state.Phase = "registering_devices"
	r.mu.Unlock()
	workers := req.Concurrency
	if workers > req.Total {
		workers = req.Total
	}
	r.mu.Lock()
	// Device growth follows account concurrency directly. Each worker first
	// claims an idle device and registers its own device only when the pool is
	// empty; there is no separate registration gate.
	r.state.DeviceRegisterWorkers = workers
	r.mu.Unlock()
	jobs := make(chan queuedVerificationAccount)
	var wg sync.WaitGroup
	var workersReady sync.WaitGroup
	workersReady.Add(workers)
	for worker := 0; worker < workers; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			var lease *verifier.Lease
			var proxyLease *verificationProxyLease
			var preparedIdentity verifier.Identity
			// Establish the worker's long-lived device before it can claim an
			// account. With 1000 workers and 10 idle devices, exactly 10 workers
			// claim those rows while the others independently register devices.
			func() {
				defer workersReady.Done()
				if ctx.Err() != nil {
					return
				}
				providerEP := (*proxyfetch.Endpoint)(nil)
				if req.AnisetteProxy {
					var proxyErr error
					proxyLease, proxyErr = proxies.Acquire(ctx)
					if proxyErr != nil {
						return
					}
					providerEP = proxyLease.Endpoint()
				}
				l, acquireErr := pool.Acquire(ctx, providerEP)
				if acquireErr != nil {
					if req.AnisetteProxy && proxyLease != nil {
						proxyLease.Reject()
						proxyLease = nil
					}
					r.updateVerifierLive(pool, proxies)
					return
				}
				identity, identityErr := l.Identity(ctx, providerEP)
				if identityErr != nil {
					l.Close()
					if req.AnisetteProxy && proxyLease != nil {
						proxyLease.Reject()
						proxyLease = nil
					}
					r.updateVerifierLive(pool, proxies)
					return
				}
				lease = l
				preparedIdentity = identity
				r.updateVerifierLive(pool, proxies)
			}()
			defer func() {
				if lease != nil {
					lease.Close()
				}
				if proxyLease != nil {
					proxyLease.Close()
				}
			}()
			for account := range jobs {
				if ctx.Err() != nil {
					return
				}
				email := strings.TrimSpace(account.Email)
				password := strings.TrimSpace(account.Password)
				var final verifier.Result
				var used *proxyfetch.Endpoint
				accountStarted := time.Now()
				history := make([]VerificationAttempt, 0, req.MaxAttempts)
				previousProxy := ""
				attempts := 0
			attemptLoop:
				for attempt := 1; attempt <= req.MaxAttempts; attempt++ {
					attempts = attempt
					attemptStarted := time.Now()
					used = nil
					proxyAction, proxyRelation := "reused", "unavailable"
					if proxyLease == nil || !proxyLease.Valid(time.Second) {
						proxyAction = "acquire_attempted"
						if proxyLease != nil {
							proxyLease.Close()
							proxyLease = nil
						}
						var proxyErr error
						proxyLease, proxyErr = proxies.Acquire(ctx)
						if proxyErr != nil {
							final = verifier.Result{Status: "error", Kind: "proxy", Stage: "acquire", Detail: "代理池暂不可用（诊断码：proxy_pool_unavailable）", DiagnosticCode: "proxy_pool_unavailable", Attempts: attempt}
							if ctx.Err() != nil {
								final = verifier.Result{Status: "canceled", Kind: "canceled", Stage: "acquire", Detail: "请求已取消", DiagnosticCode: "context_canceled", Attempts: attempt}
							}
							decision := verificationAttemptDecision(final, attempt, req.MaxAttempts, true)
							history = append(history, makeVerificationAttempt(attempt, attemptStarted, final, proxyAction, proxyRelation, decision))
							if decision == "canceled" || decision == "exhausted" {
								break
							}
							continue
						}
						proxyAction = "reacquired"
					}
					ep := proxyLease.Endpoint()
					used = ep
					currentProxy := ep.SafeAddress()
					switch {
					case previousProxy == "":
						proxyRelation = "first"
					case previousProxy == currentProxy:
						proxyRelation = "same"
					default:
						proxyRelation = "changed"
					}
					previousProxy = currentProxy
					if lease == nil {
						providerEP := (*proxyfetch.Endpoint)(nil)
						if req.AnisetteProxy {
							providerEP = ep
						}
						l, e := pool.Acquire(ctx, providerEP)
						if e != nil {
							diagnosticCode := verifier.DeviceDiagnosticCode(e)
							if req.AnisetteProxy {
								proxyLease.Reject()
								proxyLease = nil
							}
							final = verifier.Result{Status: "error", Kind: "anisette", Stage: "register", Detail: "设备注册失败（诊断码：" + diagnosticCode + "）", DiagnosticCode: diagnosticCode, Attempts: attempt}
							if ctx.Err() != nil {
								final = verifier.Result{Status: "canceled", Kind: "canceled", Stage: "register", Detail: "请求已取消", DiagnosticCode: "context_canceled", Attempts: attempt}
							}
							decision := verificationAttemptDecision(final, attempt, req.MaxAttempts, req.AnisetteProxy)
							history = append(history, makeVerificationAttempt(attempt, attemptStarted, final, proxyAction, proxyRelation, decision))
							r.updateVerifierLive(pool, proxies)
							if decision == "canceled" || decision == "exhausted" {
								break
							}
							if !waitVerificationRegistrationRetry(ctx, attempt) {
								break attemptLoop
							}
							continue
						}
						lease = l
						r.updateVerifierLive(pool, proxies)
					}
					providerEP := (*proxyfetch.Endpoint)(nil)
					if req.AnisetteProxy {
						providerEP = ep
					}
					identity := preparedIdentity
					preparedIdentity = nil
					var e error
					if identity == nil {
						identity, e = lease.Identity(ctx, providerEP)
					}
					if e != nil {
						if req.AnisetteProxy {
							proxyLease.Reject()
							proxyLease = nil
						}
						final = verifier.Result{Status: "error", Kind: "anisette", Stage: "headers", Detail: "设备公共头获取失败（诊断码：device_headers_failed）", DiagnosticCode: "device_headers_failed", Attempts: attempt}
						if ctx.Err() != nil {
							final = verifier.Result{Status: "canceled", Kind: "canceled", Stage: "headers", Detail: "请求已取消", DiagnosticCode: "context_canceled", Attempts: attempt}
						}
						decision := verificationAttemptDecision(final, attempt, req.MaxAttempts, req.AnisetteProxy)
						history = append(history, makeVerificationAttempt(attempt, attemptStarted, final, proxyAction, proxyRelation, decision))
						lease.Close()
						lease = nil
						r.updateVerifierLive(pool, proxies)
						if decision == "canceled" || decision == "exhausted" {
							break
						}
						continue
					}
					final = verifier.Check(ctx, email, password, ep, identity, verifier.Config{Timeout: time.Duration(req.TimeoutSeconds) * time.Second, Mock: req.verificationMock})
					if final.Kind == "canceled" {
						final.Status = "canceled"
					}
					final.Attempts = attempt
					reacquire := verificationReacquiresProxy(final)
					decision := verificationAttemptDecision(final, attempt, req.MaxAttempts, reacquire)
					history = append(history, makeVerificationAttempt(attempt, attemptStarted, final, proxyAction, proxyRelation, decision))
					if verificationInvalidatesHeaders(final) && lease != nil {
						lease.InvalidateHeaders()
						preparedIdentity = nil
					}
					if reacquire {
						proxyLease.Reject()
						proxyLease = nil
					}
					if decision == "conclusive" || decision == "canceled" || decision == "exhausted" {
						break
					}
				}
				final = finalizeVerificationAttempts(final, attempts, req.MaxAttempts)
				if lease != nil && lease.Complete() {
					lease.Close()
					lease = nil
				}
				row := verifierRow{Email: email, Status: final.Status, Kind: final.Kind, Stage: final.Stage, Attempts: attempts, Detail: final.Detail, HTTP: final.HTTP, MS: float64(final.Latency) / float64(time.Millisecond), TotalMS: time.Since(accountStarted).Milliseconds(), EC: final.AppleEC, AttemptHistory: history}
				if used != nil {
					row.Proxy = used.SafeAddress()
				}
				if lease != nil {
					row.Slot = lease.Slot()
					row.DeviceUses = lease.Uses()
					row.DeviceLimit = lease.Limit()
					row.DeviceID = fmt.Sprintf("device-%02d", lease.Slot())
				}
				resultWriter.Write(queuedVerificationResult{Seq: account.Seq, Row: row})
				r.updateVerifierLive(pool, proxies)
			}
		}(worker)
	}
	// Do not let fast workers drain the account queue before all configured
	// workers have established (or attempted to establish) their own device.
	workersReady.Wait()
	dispatchDone := make(chan error, 1)
	go func() {
		defer close(jobs)
		// Keep account material in memory proportional to the configured
		// concurrency rather than the total database size.
		batchSize := max(1, min(10000, workers))
		for {
			batch, err := queue.claimBatch(ctx, runID, batchSize)
			if err != nil {
				if ctx.Err() != nil {
					dispatchDone <- nil
				} else {
					dispatchDone <- err
				}
				return
			}
			if len(batch) == 0 {
				dispatchDone <- nil
				return
			}
			for _, account := range batch {
				select {
				case jobs <- account:
				case <-ctx.Done():
					dispatchDone <- nil
					return
				}
			}
		}
	}()
	wg.Wait()
	dispatchErr := <-dispatchDone
	r.updateVerifierLive(pool, proxies)
	if err := resultWriter.Close(); err != nil {
		r.finishVerification(ctx, fmt.Errorf("persist results: %w", err))
		return
	}
	if dispatchErr != nil {
		r.finishVerification(ctx, fmt.Errorf("claim queued accounts: %w", dispatchErr))
		return
	}
	r.finishVerification(ctx, nil)
}
func (r *Run) updateVerifierLive(pool *verifier.Pool, proxies *verificationProxyPool) {
	s := pool.Snapshot()
	ps := proxies.Snapshot()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.state.DeviceRegistered = s.Registered
	r.state.DeviceAvailable = s.Available
	r.state.DeviceIdle = s.Idle
	r.state.DeviceInUse = s.InUse
	r.state.DeviceRegistering = s.Registering
	r.state.PeakDeviceRegistering = max(r.state.PeakDeviceRegistering, s.Registering)
	r.state.DeviceRetired = s.Retired
	r.state.RegisterErrors = s.RegisterErrors
	r.state.ProxyCount = ps.Total
	r.state.UniqueProxyEndpoints = ps.Unique
	r.state.ProxyIdle = ps.Idle
	r.state.ProxyInUse = ps.InUse
	r.state.ProxyLeases = ps.Leases
	r.state.ProxyFetching = ps.Fetching
	r.state.ProxyExpired = ps.Expired
	r.state.ProxyDuplicates = ps.Duplicates
	r.state.ProxyRejected = ps.Rejected
	r.state.Active = s.InUse + s.Registering
	r.state.PeakActive = max(r.state.PeakActive, r.state.Active)
	r.state.Requesting = s.InUse
	r.state.PeakRequesting = max(r.state.PeakRequesting, r.state.Requesting)
	if r.state.Completed > 0 || s.InUse > 0 {
		r.state.Phase = "verifying_accounts"
	}
}
func (r *Run) applyVerificationIndex(index int, row verifierRow) {
	if r.queue != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if index < 0 || index >= len(r.state.Tasks) {
		return
	}
	task := &r.state.Tasks[index]
	if task.Status != "queued" {
		return
	}
	status := strings.TrimSpace(row.Status)
	if row.Kind == "canceled" {
		status = "canceled"
	}
	if status == "" {
		status = "error"
	}
	task.Attempt = max(1, row.Attempts)
	task.Proxy = row.Proxy
	task.HTTPStatus = row.HTTP
	task.LatencyMS = int64(row.MS + .5)
	task.VerificationStatus = status
	task.DeviceID = row.DeviceID
	task.DeviceUses = row.DeviceUses
	task.DeviceLimit = row.DeviceLimit
	task.AppleEC = cloneInt(row.EC)
	task.Detail = row.Detail
	task.VerificationKind = row.Kind
	task.VerificationStage = row.Stage
	task.VerificationAttempts = cloneVerificationAttempts(row.AttemptHistory)
	task.TotalElapsedMS = row.TotalMS
	task.UpdatedAt = time.Now()
	r.state.Completed++
	if status == "canceled" {
		task.Status = "canceled"
		task.ErrorCode = "canceled"
		task.Error = "请求已取消"
		r.state.Canceled++
	} else if conclusiveVerification(status) {
		r.state.VerificationStatus[status]++
		task.Status = "succeeded"
		r.state.Succeeded++
	} else {
		r.state.VerificationStatus[status]++
		task.Status = "failed"
		task.ErrorCode = "verification_" + safeStatusCode(status)
		task.Error = "验证未得到明确结论"
		r.state.Failed++
	}
	if r.state.VerificationDiagnostics == nil {
		r.state.VerificationDiagnostics = make(map[string]int)
	}
	for _, attempt := range row.AttemptHistory {
		if attempt.DiagnosticCode != "" {
			r.state.VerificationDiagnostics[attempt.DiagnosticCode]++
		}
	}
	r.state.Phase = "verifying_accounts"
}
func (r *Run) finishVerification(ctx context.Context, runErr error) {
	if r.queue != nil {
		r.finishQueuedVerification(ctx, runErr)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	canceled := ctx.Err() != nil
	for i := range r.state.Tasks {
		task := &r.state.Tasks[i]
		if task.Status != "queued" {
			continue
		}
		task.UpdatedAt = time.Now()
		r.state.Completed++
		if canceled {
			task.Status = "canceled"
			task.ErrorCode = "canceled"
			task.Error = "请求已取消"
			r.state.Canceled++
		} else {
			task.Status = "failed"
			task.ErrorCode = "verification_incomplete"
			if runErr != nil {
				task.Error = "纯 Go 验证运行失败"
			} else {
				task.Error = "验证未返回最终结果"
			}
			r.state.Failed++
		}
	}
	r.state.Active = 0
	r.state.Requesting = 0
	r.state.DeviceInUse = 0
	r.state.DeviceRegistering = 0
	r.state.Status = "completed"
	if canceled {
		r.state.Status = "canceled"
	}
	r.state.Phase = "finished"
	now := time.Now()
	r.state.FinishedAt = &now
	if !r.executionStarted.IsZero() {
		r.state.ExecutionMS = now.Sub(r.executionStarted).Milliseconds()
	}
}

func (r *Run) finishQueuedVerification(ctx context.Context, runErr error) {
	r.mu.Lock()
	canceled := ctx.Err() != nil
	runID := r.state.ID
	r.mu.Unlock()
	terminal := "completed"
	if canceled {
		terminal = "canceled"
	} else if runErr != nil {
		terminal = "failed"
	}
	_ = r.queue.finalizePending(runID, terminal, runErr)
	_ = r.queue.finishJob(runID, terminal, runErr)
	summary, _ := r.queue.summary(runID)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.state.Total = summary.Total
	r.state.Completed = summary.Completed
	r.state.Succeeded = summary.Succeeded
	r.state.Failed = summary.Failed
	r.state.Canceled = summary.Canceled
	r.state.VerificationStatus = summary.VerificationStatus
	r.state.VerificationDiagnostics = summary.VerificationDiagnostics
	r.state.Active = 0
	r.state.Requesting = 0
	r.state.DeviceInUse = 0
	r.state.DeviceRegistering = 0
	r.state.Status = terminal
	r.state.Phase = "finished"
	now := time.Now()
	r.state.FinishedAt = &now
	if !r.executionStarted.IsZero() {
		r.state.ExecutionMS = now.Sub(r.executionStarted).Milliseconds()
	}
}
func conclusiveVerification(status string) bool {
	switch status {
	case "valid", "wrong_password", "locked", "security_lock", "not_found", "need_2fa", "need_mac", "needs_setup", "verification_code", "security_repair", "repair_unspecified":
		return true
	}
	return false
}
func safeStatusCode(value string) string {
	var b strings.Builder
	for _, c := range strings.ToLower(value) {
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-' {
			b.WriteRune(c)
		}
	}
	if b.Len() == 0 {
		return "error"
	}
	return b.String()
}
