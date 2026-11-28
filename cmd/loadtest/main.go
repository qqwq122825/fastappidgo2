// Command loadtest exercises the HTTP run API with an explicit, operator-supplied
// proxy API. It does not run a public proxy service or generate fake successes.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

type options struct {
	responseMode                                                   string
	server, proxyAPI, target, output                               string
	total, concurrency, proxyCount, requirePeak, requireRequesting int
	timeout, poll                                                  time.Duration
	taskTimeout                                                    int
	maxAttempts                                                    int
}

type runRequest struct {
	ResponseMode   string `json:"response_mode,omitempty"`
	ProxyAPIURL    string `json:"proxy_api_url"`
	ProxyCount     int    `json:"proxy_count"`
	Total          int    `json:"total"`
	Concurrency    int    `json:"concurrency"`
	TargetURL      string `json:"target_url"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	MaxAttempts    int    `json:"max_attempts"`
}

type runSnapshot struct {
	ResponseMode         string            `json:"response_mode"`
	ProxyCount           int               `json:"proxy_count"`
	ProxyFetches         int               `json:"proxy_fetches"`
	UniqueProxyEndpoints int               `json:"unique_proxy_endpoints"`
	ID                   string            `json:"id"`
	Status               string            `json:"status"`
	Total                int               `json:"total"`
	Concurrency          int               `json:"concurrency"`
	Completed            int               `json:"completed"`
	Succeeded            int               `json:"succeeded"`
	Failed               int               `json:"failed"`
	Canceled             int               `json:"canceled"`
	Active               int               `json:"active"`
	PeakActive           int               `json:"peak_active"`
	Requesting           int               `json:"requesting"`
	PeakRequesting       int               `json:"peak_requesting"`
	Tasks                []json.RawMessage `json:"tasks,omitempty"`
	Resources            json.RawMessage   `json:"resources,omitempty"`
	PrefetchMS           json.RawMessage   `json:"prefetch_ms,omitempty"`
	ExecutionMS          json.RawMessage   `json:"execution_ms,omitempty"`
	StartSpreadMS        json.RawMessage   `json:"start_spread_ms,omitempty"`
	FirstWaveSize        json.RawMessage   `json:"first_wave_size,omitempty"`
}

type report struct {
	Success            bool        `json:"success"`
	Server             string      `json:"server"`
	Request            runRequest  `json:"request"`
	RequiredPeak       int         `json:"required_peak"`
	RequiredRequesting int         `json:"required_requesting"`
	ObservedRequesting int         `json:"observed_requesting"`
	ObservedPeak       int         `json:"observed_peak"`
	StartedAt          time.Time   `json:"started_at"`
	DurationSeconds    float64     `json:"duration_seconds"`
	Polls              int         `json:"polls"`
	Error              string      `json:"error,omitempty"`
	Run                runSnapshot `json:"run"`
}

func main() { os.Exit(realMain()) }

func realMain() int {
	o := options{}
	flag.StringVar(&o.server, "server", "http://127.0.0.1:8080", "HTTP run API base URL")
	flag.StringVar(&o.proxyAPI, "proxy-api", "", "required proxy-provider HTTP URL (use only authorized proxies)")
	flag.StringVar(&o.target, "target", "https://www.google.com/", "target URL reached through every SOCKS5 proxy")
	flag.IntVar(&o.total, "total", 1000, "number of proxy checks, 1..10000")
	flag.IntVar(&o.concurrency, "concurrency", 1000, "concurrent checks, 1..2000 and <= total")
	flag.IntVar(&o.proxyCount, "proxy-count", 1000, "proxy endpoints fetched once and reused round-robin, 1..2000")
	flag.IntVar(&o.requirePeak, "require-peak", 0, "fail unless server observed at least this many simultaneously active tasks")
	flag.IntVar(&o.requireRequesting, "require-requesting", 0, "fail unless peak_requesting proves this many actual HTTP connections were simultaneously in use")
	flag.DurationVar(&o.timeout, "timeout", 2*time.Minute, "overall run timeout")
	flag.DurationVar(&o.poll, "poll", 200*time.Millisecond, "status polling interval")
	flag.IntVar(&o.taskTimeout, "task-timeout", 15, "timeout_seconds sent to server")
	flag.StringVar(&o.responseMode, "response-mode", "status_only", "status_only (headers only) or sample_body (read up to64KiB)")
	flag.IntVar(&o.maxAttempts, "attempts", 1, "max_attempts sent to server")
	flag.StringVar(&o.output, "json", "", "optional JSON report path")
	flag.Parse()
	if err := o.validate(); err != nil {
		fmt.Fprintln(os.Stderr, "configuration:", err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	r := execute(ctx, o, os.Stdout)
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		fmt.Fprintln(os.Stderr, "report:", err)
		return 1
	}
	fmt.Println(string(data))
	if o.output != "" {
		if err := os.WriteFile(o.output, append(data, '\n'), 0600); err != nil {
			fmt.Fprintln(os.Stderr, "write report:", err)
			return 1
		}
	}
	if !r.Success {
		return 1
	}
	return 0
}

func (o options) validate() error {
	for name, raw := range map[string]string{"server": o.server, "proxy-api": o.proxyAPI, "target": o.target} {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Fragment != "" {
			return fmt.Errorf("%s must be an absolute http(s) URL without credentials or fragment", name)
		}
		if name == "server" && (u.RawQuery != "" || (u.Path != "" && u.Path != "/")) {
			return errors.New("server must be a base URL without a path or query")
		}
	}
	if o.total < 1 || o.total > 10000 {
		return errors.New("total must be 1..10000")
	}
	if o.concurrency < 1 || o.concurrency > 2000 || o.concurrency > o.total {
		return errors.New("concurrency must be 1..min(total,2000)")
	}
	if o.proxyCount < 1 || o.proxyCount > 2000 {
		return errors.New("proxy-count must be 1..2000")
	}
	if o.requirePeak < 0 || o.requirePeak > o.concurrency {
		return errors.New("require-peak must be 0..concurrency")
	}
	if o.requireRequesting < 0 || o.requireRequesting > o.concurrency {
		return errors.New("require-requesting must be 0..concurrency")
	}
	if o.timeout <= 0 || o.poll < 10*time.Millisecond {
		return errors.New("timeout must be positive and poll must be >=10ms")
	}
	if o.taskTimeout < 1 || o.taskTimeout > 120 {
		return errors.New("task-timeout must be 1..120 seconds")
	}
	if o.responseMode != "" && o.responseMode != "status_only" && o.responseMode != "sample_body" {
		return errors.New("response-mode must be status_only or sample_body")
	}
	if o.maxAttempts < 1 || o.maxAttempts > 5 {
		return errors.New("attempts must be 1..5")
	}
	return nil
}

func execute(ctx context.Context, o options, progress io.Writer) (r report) {
	r.Server = strings.TrimRight(o.server, "/")
	r.RequiredPeak = o.requirePeak
	r.RequiredRequesting = o.requireRequesting
	r.StartedAt = time.Now().UTC()
	r.Request = runRequest{ResponseMode: o.responseMode, ProxyAPIURL: o.proxyAPI, ProxyCount: o.proxyCount, Total: o.total, Concurrency: o.concurrency, TargetURL: o.target, TimeoutSeconds: o.taskTimeout, MaxAttempts: o.maxAttempts}
	defer func() { r.DurationSeconds = time.Since(r.StartedAt).Seconds() }()
	transport := http.DefaultTransport.(*http.Transport).Clone()
	client := &http.Client{Timeout: 10 * time.Second, Transport: transport}
	defer transport.CloseIdleConnections()
	reqData, _ := json.Marshal(r.Request)
	// A provider URL can contain account keys. Keep the wire request exact but
	// never serialize the URL into the user-facing or on-disk test report.
	r.Request.ProxyAPIURL = "[REDACTED]"
	var created runSnapshot
	if err := requestJSON(ctx, client, http.MethodPost, r.Server+"/api/runs", string(reqData), &created); err != nil {
		r.Error = "create run: " + err.Error()
		return
	}
	if created.ID == "" {
		r.Error = "create run response has no id"
		return
	}
	r.Run = created
	runURL := r.Server + "/api/runs/" + url.PathEscape(created.ID)
	ticker := time.NewTicker(o.poll)
	defer ticker.Stop()
	lastProgress := ""
	for {
		var s runSnapshot
		if err := requestJSON(ctx, client, http.MethodGet, runURL, "", &s); err != nil {
			r.Error = "poll run: " + err.Error()
			cancelRemote(client, runURL)
			return
		}
		r.Polls++
		r.Run = s
		if s.PeakActive > r.ObservedPeak {
			r.ObservedPeak = s.PeakActive
		}
		if s.PeakRequesting > r.ObservedRequesting {
			r.ObservedRequesting = s.PeakRequesting
		}
		if s.Requesting > r.ObservedRequesting {
			r.ObservedRequesting = s.Requesting
		}
		if s.Active > r.ObservedPeak {
			r.ObservedPeak = s.Active
		}
		line := fmt.Sprintf("run=%s status=%s completed=%d/%d succeeded=%d failed=%d canceled=%d active=%d peak=%d", s.ID, s.Status, s.Completed, s.Total, s.Succeeded, s.Failed, s.Canceled, s.Active, s.PeakActive) + fmt.Sprintf(" requesting=%d peak_requesting=%d", s.Requesting, s.PeakRequesting)
		if line != lastProgress {
			fmt.Fprintln(progress, line)
			lastProgress = line
		}
		if s.ID != created.ID {
			r.Error = "server returned a different run id"
			cancelRemote(client, runURL)
			return
		}
		switch s.Status {
		case "completed":
			r.Error = validateCompletion(s, o, r.ObservedPeak)
			if r.Error == "" && r.ObservedRequesting < o.requireRequesting {
				r.Error = fmt.Sprintf("peak actual HTTP requests %d below required %d", r.ObservedRequesting, o.requireRequesting)
			}
			r.Success = r.Error == ""
			return
		case "canceled":
			r.Error = "run was canceled"
			return
		case "running":
		default:
			r.Error = "unknown run status: " + s.Status
			cancelRemote(client, runURL)
			return
		}
		select {
		case <-ctx.Done():
			r.Error = ctx.Err().Error()
			cancelRemote(client, runURL)
			return
		case <-ticker.C:
		}
	}
}

func validateCompletion(s runSnapshot, o options, peak int) string {
	if s.Total != o.total || s.Concurrency != o.concurrency {
		return fmt.Sprintf("run parameters changed: total=%d concurrency=%d", s.Total, s.Concurrency)
	}
	if s.Completed != o.total || s.Succeeded != o.total || s.Failed != 0 || s.Canceled != 0 || s.Active != 0 {
		return fmt.Sprintf("not all tasks succeeded: completed=%d succeeded=%d failed=%d canceled=%d active=%d", s.Completed, s.Succeeded, s.Failed, s.Canceled, s.Active)
	}
	if peak < o.requirePeak {
		return fmt.Sprintf("peak concurrency %d below required %d", peak, o.requirePeak)
	}
	return ""
}

func requestJSON(ctx context.Context, c *http.Client, method, endpoint, body string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	const maxBody = 16 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return err
	}
	if len(data) > maxBody {
		return errors.New("API response exceeds 16 MiB")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if len(data) > 512 {
			data = data[:512]
		}
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	return nil
}

func cancelRemote(c *http.Client, runURL string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = requestJSON(ctx, c, http.MethodPost, runURL+"/cancel", "", nil)
}
