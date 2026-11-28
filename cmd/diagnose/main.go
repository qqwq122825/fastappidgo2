// Command diagnose performs a small, paired response-mode diagnostic. Provider
// credentials are accepted only through PROXY_API_URL, never a command flag.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
	"time"

	"concurrentgo/internal/proxyfetch"
	"concurrentgo/internal/resources"
)

type options struct {
	connections       int
	timeout, proxyTTL time.Duration
	target, output    string
}

type taskResult struct {
	Batch      string                  `json:"batch"`
	Round      int                     `json:"round"`
	Slot       int                     `json:"slot"`
	Endpoint   string                  `json:"endpoint"`
	Mode       proxyfetch.ResponseMode `json:"mode"`
	Status     string                  `json:"status"`
	HTTPStatus int                     `json:"http_status"`
	ErrorCode  string                  `json:"error_code,omitempty"`
	Error      string                  `json:"error,omitempty"`
	Timing     proxyfetch.Timing       `json:"timing"`
	WallMS     float64                 `json:"wall_ms"`
	StartedAt  time.Time               `json:"started_at"`
	FinishedAt time.Time               `json:"finished_at"`
}

type distribution struct {
	Count  int      `json:"count"`
	Min    *float64 `json:"min,omitempty"`
	Median *float64 `json:"median,omitempty"`
	P95    *float64 `json:"p95,omitempty"`
	Max    *float64 `json:"max,omitempty"`
}

type modeSummary struct {
	Tasks            int            `json:"tasks"`
	Successes        int            `json:"successes"`
	Failures         int            `json:"failures"`
	Expired          int            `json:"expired"`
	ErrorCodes       map[string]int `json:"error_codes"`
	HeadersMS        distribution   `json:"successful_headers_ms"`
	ConnectMS        distribution   `json:"successful_connect_ms"`
	ProxyDialMS      distribution   `json:"successful_proxy_dial_ms"`
	SocksHandshakeMS distribution   `json:"successful_socks_handshake_ms"`
	TLSMS            distribution   `json:"successful_tls_ms"`
	TTFBMS           distribution   `json:"successful_ttfb_ms"`
	BodyReadMS       distribution   `json:"successful_body_read_ms"`
	TotalMS          distribution   `json:"successful_total_ms"`
}

type pairedResult struct {
	Batch           string  `json:"batch"`
	Slot            int     `json:"slot"`
	Endpoint        string  `json:"endpoint"`
	HeadersDeltaMS  float64 `json:"sample_body_minus_status_only_headers_ms"`
	BodyReadDeltaMS float64 `json:"sample_body_minus_status_only_body_read_ms"`
	TotalDeltaMS    float64 `json:"sample_body_minus_status_only_total_ms"`
}

type pairedSummary struct {
	BothSucceeded   int            `json:"both_succeeded"`
	ExcludedPairs   int            `json:"excluded_pairs"`
	HeadersDeltaMS  distribution   `json:"sample_body_minus_status_only_headers_ms"`
	BodyReadDeltaMS distribution   `json:"sample_body_minus_status_only_body_read_ms"`
	TotalDeltaMS    distribution   `json:"sample_body_minus_status_only_total_ms"`
	Pairs           []pairedResult `json:"pairs"`
}

type roundResult struct {
	Batch              string                  `json:"batch"`
	Round              int                     `json:"round"`
	Mode               proxyfetch.ResponseMode `json:"mode"`
	StartedAt          time.Time               `json:"started_at"`
	FinishedAt         time.Time               `json:"finished_at"`
	WallMS             float64                 `json:"wall_ms"`
	StartSpreadMS      float64                 `json:"worker_start_spread_ms"`
	RequestedTimeoutMS float64                 `json:"requested_timeout_ms"`
	LeaseRemainingMS   float64                 `json:"lease_remaining_ms_at_round_start"`
	EffectiveTimeoutMS float64                 `json:"effective_timeout_ms_at_round_start"`
	Summary            modeSummary             `json:"summary"`
	RoundResources     resources.Stats         `json:"round_resources"`
	Tasks              []taskResult            `json:"tasks"`
}

type batchResult struct {
	Batch           string    `json:"batch"`
	FetchStartedAt  time.Time `json:"fetch_started_at"`
	FetchFinishedAt time.Time `json:"fetch_finished_at"`
	FetchMS         float64   `json:"fetch_ms"`
	LeaseDeadline   time.Time `json:"lease_deadline"`
	Endpoints       int       `json:"endpoints"`
	UniqueEndpoints int       `json:"unique_endpoints"`
	Fetches         int       `json:"fetches"`
	ErrorCode       string    `json:"error_code,omitempty"`
	Error           string    `json:"error,omitempty"`
}

type diagnosticReport struct {
	StopReason                 string                                  `json:"stop_reason,omitempty"`
	Version                    int                                     `json:"version"`
	Status                     string                                  `json:"status"`
	DiagnosticFinished         bool                                    `json:"diagnostic_finished"`
	StartedAt                  time.Time                               `json:"started_at"`
	FinishedAt                 time.Time                               `json:"finished_at"`
	WallMS                     float64                                 `json:"wall_ms"`
	Target                     string                                  `json:"target"`
	Connections                int                                     `json:"connections"`
	TimeoutSeconds             float64                                 `json:"timeout_seconds"`
	ProxyTTLSeconds            float64                                 `json:"proxy_ttl_seconds"`
	LeaseSafetySeconds         int                                     `json:"lease_safety_seconds"`
	ProviderSource             string                                  `json:"provider_source"`
	ProviderFetches            int                                     `json:"provider_fetches"`
	CrossBatchEndpointOverlap  int                                     `json:"cross_batch_endpoint_overlap"`
	ModeSummaries              map[proxyfetch.ResponseMode]modeSummary `json:"mode_summaries"`
	Paired                     pairedSummary                           `json:"paired"`
	Batches                    []batchResult                           `json:"batches"`
	Rounds                     []roundResult                           `json:"rounds"`
	ResourcesScope             string                                  `json:"resources_scope"`
	DiagnosticProcessResources resources.Stats                         `json:"diagnostic_process_resources"`
	Limitations                []string                                `json:"limitations"`
}

type dependencies struct {
	fetch func(context.Context, string, int) ([]proxyfetch.Endpoint, error)
	visit func(context.Context, proxyfetch.Endpoint, string, func(string), proxyfetch.VisitOptions) (int, proxyfetch.Timing, error)
}

func main() { os.Exit(realMain()) }
func realMain() int {
	o := options{}
	flag.IntVar(&o.connections, "connections", 20, "connections per round, 1..100; fixed AB/BA order, no retries")
	flag.DurationVar(&o.timeout, "timeout", 20*time.Second, "per-request timeout, 1s..120s")
	flag.DurationVar(&o.proxyTTL, "proxy-ttl", 60*time.Second, "proxy lifetime, counted from before fetching each batch; fixed 5s safety margin")
	flag.StringVar(&o.target, "target", "https://www.google.com/", "same authorized HTTP(S) target for all rounds")
	flag.StringVar(&o.output, "json", "", "required absolute path for a new full JSON report")
	flag.Parse()
	if err := o.validate(); err != nil {
		fmt.Fprintln(os.Stderr, "configuration:", err)
		return 2
	}
	provider := os.Getenv("PROXY_API_URL")
	if !validProvider(provider) {
		fmt.Fprintln(os.Stderr, "configuration: PROXY_API_URL must contain a valid HTTP(S) provider URL; value suppressed")
		return 2
	}
	if _, err := os.Stat(o.output); !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(os.Stderr, "configuration: report path must be a new file")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	report, exitCode := execute(ctx, o, provider, dependencies{fetch: proxyfetch.FetchBatch, visit: proxyfetch.VisitDetailedWithOptions})
	if err := writeReport(o.output, report); err != nil {
		fmt.Fprintln(os.Stderr, "report: could not write or verify JSON report")
		return 1
	}
	printSummary(report, o.output)
	return exitCode
}

func (o options) validate() error {
	if o.connections < 1 || o.connections > 100 {
		return errors.New("connections must be 1..100; this command never scales itself to 1000")
	}
	if o.timeout < time.Second || o.timeout > 120*time.Second {
		return errors.New("timeout must be 1s..120s")
	}
	if o.proxyTTL <= 5*time.Second || o.proxyTTL > 24*time.Hour {
		return errors.New("proxy-ttl must be >5s and <=24h")
	}
	u, err := url.Parse(o.target)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Fragment != "" {
		return errors.New("target must be an absolute HTTP(S) URL without credentials or fragment")
	}
	if o.output == "" || !filepath.IsAbs(o.output) {
		return errors.New("json must name an absolute report path")
	}
	return nil
}
func validProvider(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && len(raw) <= 16384 && u.Hostname() != "" && (u.Scheme == "http" || u.Scheme == "https") && u.Fragment == ""
}

func execute(ctx context.Context, o options, provider string, d dependencies) (r diagnosticReport, exitCode int) {
	r = diagnosticReport{Version: 1, Status: "running", StartedAt: time.Now(), Target: o.target, Connections: o.connections, TimeoutSeconds: o.timeout.Seconds(), ProxyTTLSeconds: o.proxyTTL.Seconds(), LeaseSafetySeconds: 5, ProviderSource: "PROXY_API_URL (redacted)", ResourcesScope: "CPU, memory and FD samples belong only to this diagnose tool process. They are NOT the HTTP service, browser, proxy gateway, remote target or whole-machine usage. Round resources cover each round; diagnostic_process_resources covers the whole tool run.", Limitations: []string{"Fixed batches A/B use status_only->sample_body and sample_body->status_only respectively; same batch slots reuse exactly the same fetched endpoints. New fetch calls do not prove different exit IPs or independent gateway capacity.", "Any HTTP429 in a completed round stops all later rounds and provider fetching; completed results are kept and the diagnostic exits0 with status stopped_rate_limited.", "This is a small paired diagnostic, not a 1000-connection capacity test. No target retries and exactly one logical provider FetchBatch call per batch.", "Both rounds share one lease ending at fetch-start + proxy-ttl - 5s. A shorter remaining lease truncates the second round's request budget; it is never renewed. Expiry is a failure classified proxy_expired.", "proxy_dial_ms includes dialing the proxy TCP port and proxy-hostname DNS if applicable. socks_handshake_ms is connect_ms minus proxy_dial_ms: it includes SOCKS negotiation AND proxy-side target DNS/connect, not protocol bytes alone.", "headers_ms is measured until Do returns response headers and can include redirects/internal intermediate-body handling. body_read_ms measures only this tool's final response-body read; sample_body is bounded to64KiB, not a full-page download.", "Paired deltas include only pairs in which both modes succeeded; excluded failures can cause survivorship bias. Median is the conventional central median; p95 is nearest rank.", "CPU percent uses one logical core=100%; instantaneous/peak CPU only accept windows >=250ms. RSS/FD availability depends on OS; final FD value is not the peak. Exit0 means protocol finished, not all requests succeeded."}}
	allResources := startResourceCollector()
	defer func() {
		r.FinishedAt = time.Now()
		r.WallMS = ms(r.FinishedAt.Sub(r.StartedAt))
		r.DiagnosticProcessResources = allResources.finish()
		r.ModeSummaries, r.Paired = summarize(r.Rounds)
	}()
	endpointSets := make([]map[string]struct{}, 0, 2)
	orders := [][]proxyfetch.ResponseMode{{proxyfetch.StatusOnly, proxyfetch.SampleBody}, {proxyfetch.SampleBody, proxyfetch.StatusOnly}}
	for b, order := range orders {
		if ctx.Err() != nil {
			r.Status = "canceled"
			return r, 1
		}
		batch := batchResult{Batch: string(rune('A' + b)), FetchStartedAt: time.Now(), Fetches: 1}
		batch.LeaseDeadline = batch.FetchStartedAt.Add(o.proxyTTL - 5*time.Second)
		r.ProviderFetches++
		fetchCtx, cancel := context.WithTimeout(ctx, o.timeout)
		endpoints, err := d.fetch(fetchCtx, provider, o.connections)
		cancel()
		batch.FetchFinishedAt = time.Now()
		batch.FetchMS = ms(batch.FetchFinishedAt.Sub(batch.FetchStartedAt))
		batch.Endpoints = len(endpoints)
		if err != nil {
			batch.ErrorCode, batch.Error = safeDiagnosticError(err, false)
			r.Batches = append(r.Batches, batch)
			r.Status = "provider_failed"
			return r, 1
		}
		if len(endpoints) != o.connections {
			batch.ErrorCode = "provider_count_mismatch"
			batch.Error = "Provider returned a different endpoint count; no refill or retry was attempted."
			r.Batches = append(r.Batches, batch)
			r.Status = "provider_failed"
			return r, 1
		}
		unique := make(map[string]struct{})
		for _, ep := range endpoints {
			unique[ep.SafeAddress()] = struct{}{}
		}
		batch.UniqueEndpoints = len(unique)
		endpointSets = append(endpointSets, unique)
		r.Batches = append(r.Batches, batch)
		for _, mode := range order {
			round := runRound(ctx, o, d, endpoints, batch.Batch, len(r.Rounds)+1, mode, batch.LeaseDeadline)
			r.Rounds = append(r.Rounds, round)
			for _, task := range round.Tasks {
				if task.HTTPStatus == 429 {
					r.Status = "stopped_rate_limited"
					r.StopReason = "HTTP 429 observed in a completed round; all later rounds and provider fetches were skipped."
					r.DiagnosticFinished = true
					return r, 0
				}
			}
			if ctx.Err() != nil {
				r.Status = "canceled"
				return r, 1
			}
		}
	}
	for endpoint := range endpointSets[0] {
		if _, ok := endpointSets[1][endpoint]; ok {
			r.CrossBatchEndpointOverlap++
		}
	}
	r.Status = "completed"
	r.DiagnosticFinished = true
	return r, 0
}

func runRound(ctx context.Context, o options, d dependencies, endpoints []proxyfetch.Endpoint, batch string, number int, mode proxyfetch.ResponseMode, lease time.Time) roundResult {
	r := roundResult{Batch: batch, Round: number, Mode: mode, RequestedTimeoutMS: ms(o.timeout), Tasks: make([]taskResult, len(endpoints))}
	collector := startResourceCollector()
	var wg, ready sync.WaitGroup
	gate := make(chan struct{})
	wg.Add(len(endpoints))
	ready.Add(len(endpoints))
	for i, ep := range endpoints {
		go func(i int, ep proxyfetch.Endpoint) {
			defer wg.Done()
			ready.Done()
			<-gate
			result := taskResult{Batch: batch, Round: number, Slot: i + 1, Endpoint: ep.SafeAddress(), Mode: mode, Status: "failed", StartedAt: time.Now()}
			defer func() {
				result.FinishedAt = time.Now()
				result.WallMS = ms(result.FinishedAt.Sub(result.StartedAt))
				r.Tasks[i] = result
			}()
			if ctx.Err() != nil {
				result.ErrorCode = "canceled"
				result.Error = "Diagnostic was canceled."
				return
			}
			if !result.StartedAt.Before(lease) {
				result.ErrorCode = "proxy_expired"
				result.Error = "The original proxy lease safety deadline has expired."
				return
			}
			requestCtx, cancel := context.WithTimeout(ctx, o.timeout)
			defer cancel()
			if deadline, _ := requestCtx.Deadline(); lease.Before(deadline) {
				var leaseCancel context.CancelFunc
				requestCtx, leaseCancel = context.WithDeadline(requestCtx, lease)
				defer leaseCancel()
			}
			status, timing, err := d.visit(requestCtx, ep, o.target, nil, proxyfetch.VisitOptions{ResponseMode: mode})
			result.HTTPStatus = status
			result.Timing = timing
			expired := !time.Now().Before(lease) && ctx.Err() == nil
			if err == nil && requestCtx.Err() != nil {
				err = requestCtx.Err()
			}
			if err != nil {
				result.ErrorCode, result.Error = safeDiagnosticError(err, expired)
				return
			}
			result.Status = "succeeded"
		}(i, ep)
	}
	ready.Wait()
	r.StartedAt = time.Now()
	r.LeaseRemainingMS = math.Max(0, ms(lease.Sub(r.StartedAt)))
	r.EffectiveTimeoutMS = math.Min(r.RequestedTimeoutMS, r.LeaseRemainingMS)
	close(gate)
	wg.Wait()
	r.FinishedAt = time.Now()
	r.WallMS = ms(r.FinishedAt.Sub(r.StartedAt))
	r.RoundResources = collector.finish()
	if len(r.Tasks) > 0 {
		first, last := r.Tasks[0].StartedAt, r.Tasks[0].StartedAt
		for _, task := range r.Tasks {
			if task.StartedAt.Before(first) {
				first = task.StartedAt
			}
			if task.StartedAt.After(last) {
				last = task.StartedAt
			}
		}
		r.StartSpreadMS = ms(last.Sub(first))
	}
	r.Summary = summaryForTasks(r.Tasks)
	return r
}

func safeDiagnosticError(err error, expired bool) (string, string) {
	if expired {
		return "proxy_expired", "The original proxy lease safety deadline has expired; it was not renewed."
	}
	if errors.Is(err, context.Canceled) {
		return "canceled", "Diagnostic was canceled."
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout", "Request timed out."
	}
	var own *proxyfetch.Error
	if errors.As(err, &own) {
		return own.Code, own.Message
	}
	return "request_failed", "Request failed; underlying sensitive error details were suppressed."
}
func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func describe(values []float64) distribution {
	r := distribution{Count: len(values)}
	if len(values) == 0 {
		return r
	}
	v := append([]float64(nil), values...)
	sort.Float64s(v)
	low, high, p95 := v[0], v[len(v)-1], v[int(math.Ceil(.95*float64(len(v))))-1]
	median := v[len(v)/2]
	if len(v)%2 == 0 {
		median = (v[len(v)/2-1] + median) / 2
	}
	r.Min = &low
	r.Max = &high
	r.Median = &median
	r.P95 = &p95
	return r
}
func summaryForTasks(tasks []taskResult) modeSummary {
	r := modeSummary{Tasks: len(tasks), ErrorCodes: make(map[string]int)}
	var headers, body, total, connect, proxyDial, socks, tls, ttfb []float64
	for _, t := range tasks {
		if t.Status == "succeeded" {
			r.Successes++
			connect = append(connect, t.Timing.ConnectMS)
			proxyDial = append(proxyDial, t.Timing.ProxyDialMS)
			socks = append(socks, t.Timing.SocksHandshakeMS)
			tls = append(tls, t.Timing.TLSMS)
			ttfb = append(ttfb, t.Timing.TTFBMS)
			headers = append(headers, t.Timing.HeadersMS)
			body = append(body, t.Timing.BodyReadMS)
			total = append(total, t.Timing.TotalMS)
		} else {
			r.Failures++
			r.ErrorCodes[t.ErrorCode]++
			if t.ErrorCode == "proxy_expired" {
				r.Expired++
			}
		}
	}
	r.ConnectMS = describe(connect)
	r.ProxyDialMS = describe(proxyDial)
	r.SocksHandshakeMS = describe(socks)
	r.TLSMS = describe(tls)
	r.TTFBMS = describe(ttfb)
	r.HeadersMS = describe(headers)
	r.BodyReadMS = describe(body)
	r.TotalMS = describe(total)
	return r
}
func summarize(rounds []roundResult) (map[proxyfetch.ResponseMode]modeSummary, pairedSummary) {
	modes := map[proxyfetch.ResponseMode][]taskResult{proxyfetch.StatusOnly: nil, proxyfetch.SampleBody: nil}
	pairs := make(map[string]map[proxyfetch.ResponseMode]taskResult)
	for _, round := range rounds {
		for _, t := range round.Tasks {
			modes[t.Mode] = append(modes[t.Mode], t)
			key := fmt.Sprintf("%s/%03d", t.Batch, t.Slot)
			if pairs[key] == nil {
				pairs[key] = make(map[proxyfetch.ResponseMode]taskResult)
			}
			pairs[key][t.Mode] = t
		}
	}
	summaries := make(map[proxyfetch.ResponseMode]modeSummary)
	for mode, tasks := range modes {
		summaries[mode] = summaryForTasks(tasks)
	}
	paired := pairedSummary{Pairs: make([]pairedResult, 0)}
	keys := make([]string, 0, len(pairs))
	for key := range pairs {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var headers, body, total []float64
	for _, key := range keys {
		status, hasStatus := pairs[key][proxyfetch.StatusOnly]
		sample, hasSample := pairs[key][proxyfetch.SampleBody]
		if !hasStatus || !hasSample || status.Status != "succeeded" || sample.Status != "succeeded" {
			paired.ExcludedPairs++
			continue
		}
		delta := pairedResult{Batch: status.Batch, Slot: status.Slot, Endpoint: status.Endpoint, HeadersDeltaMS: sample.Timing.HeadersMS - status.Timing.HeadersMS, BodyReadDeltaMS: sample.Timing.BodyReadMS - status.Timing.BodyReadMS, TotalDeltaMS: sample.Timing.TotalMS - status.Timing.TotalMS}
		paired.BothSucceeded++
		paired.Pairs = append(paired.Pairs, delta)
		headers = append(headers, delta.HeadersDeltaMS)
		body = append(body, delta.BodyReadDeltaMS)
		total = append(total, delta.TotalDeltaMS)
	}
	paired.HeadersDeltaMS = describe(headers)
	paired.BodyReadDeltaMS = describe(body)
	paired.TotalDeltaMS = describe(total)
	return summaries, paired
}

type resourceCollector struct {
	sampler    *resources.Sampler
	stop, done chan struct{}
	once       sync.Once
}

func startResourceCollector() *resourceCollector {
	c := &resourceCollector{sampler: resources.New(), stop: make(chan struct{}), done: make(chan struct{})}
	_ = c.sampler.Sample()
	go func() {
		defer close(c.done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				_ = c.sampler.Sample()
			case <-c.stop:
				return
			}
		}
	}()
	return c
}
func (c *resourceCollector) finish() resources.Stats {
	c.once.Do(func() { close(c.stop) })
	<-c.done
	return c.sampler.Sample()
}

func writeReport(path string, r diagnosticReport) error {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(append(data, '\n'))
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(path)
		return errors.New("report write failed")
	}
	reopened, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var check diagnosticReport
	if err = json.Unmarshal(reopened, &check); err != nil {
		return err
	}
	if check.Status != r.Status || len(check.Rounds) != len(r.Rounds) {
		return errors.New("report verification failed")
	}
	return nil
}
func printSummary(r diagnosticReport, path string) {
	type shortRound struct {
		Batch     string                  `json:"batch"`
		Round     int                     `json:"round"`
		Mode      proxyfetch.ResponseMode `json:"mode"`
		Summary   modeSummary             `json:"summary"`
		Resources resources.Stats         `json:"round_resources"`
	}
	short := make([]shortRound, 0, len(r.Rounds))
	for _, round := range r.Rounds {
		short = append(short, shortRound{round.Batch, round.Round, round.Mode, round.Summary, round.RoundResources})
	}
	payload := struct {
		StopReason       string          `json:"stop_reason,omitempty"`
		Status           string          `json:"status"`
		Finished         bool            `json:"diagnostic_finished"`
		Report           string          `json:"report"`
		ProviderFetches  int             `json:"provider_fetches"`
		Rounds           []shortRound    `json:"rounds"`
		PairedCount      int             `json:"both_succeeded_pairs"`
		PairedTotalDelta distribution    `json:"paired_sample_body_minus_status_only_total_ms"`
		Resources        resources.Stats `json:"diagnostic_process_resources"`
		Scope            string          `json:"resources_scope"`
	}{r.StopReason, r.Status, r.DiagnosticFinished, path, r.ProviderFetches, short, r.Paired.BothSucceeded, r.Paired.TotalDeltaMS, r.DiagnosticProcessResources, r.ResourcesScope}
	_ = json.NewEncoder(os.Stdout).Encode(payload)
}
