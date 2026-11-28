package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"concurrentgo/internal/proxyfetch"
)

func testOptions(t *testing.T) options {
	t.Helper()
	return options{connections: 2, timeout: time.Second, proxyTTL: 60 * time.Second, target: "https://www.google.com/", output: filepath.Join(t.TempDir(), "report.json")}
}
func fakeEndpoints(n int) []proxyfetch.Endpoint {
	eps := make([]proxyfetch.Endpoint, n)
	for i := range eps {
		eps[i] = proxyfetch.Endpoint{Host: "127.0.0.1", Port: 19000 + i, Username: "PRIVATE_USER", Password: "PRIVATE_PASSWORD"}
	}
	return eps
}

func TestConfigurationBounds(t *testing.T) {
	o := testOptions(t)
	if err := o.validate(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*options)
	}{
		{"zero", func(o *options) { o.connections = 0 }},
		{"1000notallowed", func(o *options) { o.connections = 1000 }},
		{"timeout", func(o *options) { o.timeout = time.Millisecond }},
		{"ttl", func(o *options) { o.proxyTTL = 5 * time.Second }},
		{"target credentials", func(o *options) { o.target = "https://user:secret@localhost/" }},
		{"relative report", func(o *options) { o.output = "report.json" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := testOptions(t)
			tc.change(&o)
			if err := o.validate(); err == nil {
				t.Fatal("expected invalid configuration")
			}
		})
	}
	for _, raw := range []string{"", "file:///secret", "socks5://localhost:1080", "https://localhost/#secret"} {
		if validProvider(raw) {
			t.Errorf("invalid provider accepted")
		}
	}
	if !validProvider("https://user:secret@localhost/provider?key=secret") {
		t.Fatal("env-only provider URL should allow hidden credentials")
	}
}

func TestFixedABBAProtocolNoCredentialSerialization(t *testing.T) {
	o := testOptions(t)
	var fetches, visits atomic.Int32
	d := dependencies{
		fetch: func(ctx context.Context, provider string, count int) ([]proxyfetch.Endpoint, error) {
			fetches.Add(1)
			if provider != "http://provider.invalid/?key=PRIVATE_KEY" || count != 2 {
				t.Error("wire provider URL/count changed")
			}
			return fakeEndpoints(count), nil
		},
		visit: func(ctx context.Context, ep proxyfetch.Endpoint, target string, _ func(string), opts proxyfetch.VisitOptions) (int, proxyfetch.Timing, error) {
			visits.Add(1)
			if ep.Password != "PRIVATE_PASSWORD" {
				t.Error("private endpoint credentials lost before network layer")
			}
			timing := proxyfetch.Timing{HeadersMS: 2, TotalMS: 2, ConnectMS: 1, ProxyDialMS: .25, SocksHandshakeMS: .75}
			if opts.ResponseMode == proxyfetch.SampleBody {
				timing.BodyReadMS = 5
				timing.BodyBytes = 64
				timing.TotalMS = 7
			}
			return 200, timing, nil
		},
	}
	r, exit := execute(context.Background(), o, "http://provider.invalid/?key=PRIVATE_KEY", d)
	if exit != 0 || !r.DiagnosticFinished || r.Status != "completed" {
		t.Fatalf("status=%s exit=%d", r.Status, exit)
	}
	if fetches.Load() != 2 || r.ProviderFetches != 2 || visits.Load() != 8 || len(r.Batches) != 2 || len(r.Rounds) != 4 {
		t.Fatal("unexpected fetch/visit count")
	}
	gotModes := []proxyfetch.ResponseMode{}
	for _, round := range r.Rounds {
		gotModes = append(gotModes, round.Mode)
		if round.Summary.Successes != 2 || len(round.Tasks) != 2 {
			t.Fatal("bad round counts")
		}
		if round.RoundResources.Samples < 2 {
			t.Fatal("round CPU primer/final samples missing")
		}
	}
	wantModes := []proxyfetch.ResponseMode{proxyfetch.StatusOnly, proxyfetch.SampleBody, proxyfetch.SampleBody, proxyfetch.StatusOnly}
	if !reflect.DeepEqual(gotModes, wantModes) {
		t.Fatalf("modes=%v", gotModes)
	}
	for _, batch := range r.Batches {
		if batch.LeaseDeadline.Sub(batch.FetchStartedAt) != 55*time.Second {
			t.Fatal("lease was not anchored before provider fetch")
		}
	}
	if r.CrossBatchEndpointOverlap != 2 || r.Paired.BothSucceeded != 4 || r.Paired.ExcludedPairs != 0 {
		t.Fatal("bad paired identity tracking")
	}
	if r.Paired.TotalDeltaMS.Median == nil || *r.Paired.TotalDeltaMS.Median != 5 {
		t.Fatalf("paired delta=%+v", r.Paired)
	}
	if m := r.ModeSummaries[proxyfetch.StatusOnly]; m.ProxyDialMS.Median == nil || *m.ProxyDialMS.Median != .25 || m.SocksHandshakeMS.Median == nil || *m.SocksHandshakeMS.Median != .75 {
		t.Fatal("proxy TCP/SOCKS split dropped from summary")
	}
	if r.DiagnosticProcessResources.Samples < 2 {
		t.Fatal("overall CPU samples missing")
	}
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"PRIVATE_KEY", "PRIVATE_USER", "PRIVATE_PASSWORD", "provider.invalid"} {
		if strings.Contains(string(data), secret) {
			t.Fatalf("secret %s leaked", secret)
		}
	}
	if err := writeReport(o.output, r); err != nil {
		t.Fatal(err)
	}
	reopened, err := os.ReadFile(o.output)
	if err != nil {
		t.Fatal(err)
	}
	var parsed diagnosticReport
	if err := json.Unmarshal(reopened, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Paired.BothSucceeded != 4 {
		t.Fatal("report roundtrip failed")
	}
	if err := writeReport(o.output, r); err == nil {
		t.Fatal("report overwrote existing artifact")
	}
}

func TestWorkerGateOverlapsAllVisits(t *testing.T) {
	o := testOptions(t)
	o.connections = 20
	entered := make(chan struct{}, 20)
	release := make(chan struct{})
	d := dependencies{visit: func(ctx context.Context, ep proxyfetch.Endpoint, target string, _ func(string), opts proxyfetch.VisitOptions) (int, proxyfetch.Timing, error) {
		entered <- struct{}{}
		select {
		case <-release:
			return 200, proxyfetch.Timing{}, nil
		case <-ctx.Done():
			return 0, proxyfetch.Timing{}, ctx.Err()
		}
	}}
	done := make(chan roundResult, 1)
	go func() {
		done <- runRound(context.Background(), o, d, fakeEndpoints(20), "A", 1, proxyfetch.StatusOnly, time.Now().Add(time.Second))
	}()
	timeout := time.NewTimer(time.Second)
	defer timeout.Stop()
	for i := 0; i < 20; i++ {
		select {
		case <-entered:
		case <-timeout.C:
			t.Fatal("workers were serial rather than overlapping")
		}
	}
	close(release)
	r := <-done
	if r.Summary.Successes != 20 {
		t.Fatal("expected all gate-released workers")
	}
}

func TestLeaseNotRenewedAndExpiryNotHidden(t *testing.T) {
	o := testOptions(t)
	var visits atomic.Int32
	d := dependencies{visit: func(ctx context.Context, ep proxyfetch.Endpoint, target string, _ func(string), opts proxyfetch.VisitOptions) (int, proxyfetch.Timing, error) {
		visits.Add(1)
		<-ctx.Done()
		return 0, proxyfetch.Timing{TotalMS: 10}, ctx.Err()
	}}
	deadline := time.Now().Add(40 * time.Millisecond)
	first := runRound(context.Background(), o, d, fakeEndpoints(2), "A", 1, proxyfetch.StatusOnly, deadline)
	second := runRound(context.Background(), o, d, fakeEndpoints(2), "A", 2, proxyfetch.SampleBody, deadline)
	if first.Summary.Expired != 2 || second.Summary.Expired != 2 || visits.Load() != 2 {
		t.Fatalf("lease got renewed or expired tasks visited: first=%+v second=%+v visits=%d", first.Summary, second.Summary, visits.Load())
	}
	if first.EffectiveTimeoutMS >= first.RequestedTimeoutMS || second.EffectiveTimeoutMS != 0 {
		t.Fatal("short lease budget not explicit")
	}
	for _, round := range []roundResult{first, second} {
		for _, task := range round.Tasks {
			if task.ErrorCode != "proxy_expired" {
				t.Fatalf("error code=%s", task.ErrorCode)
			}
		}
	}
}

func TestFailuresFinishDiagnosticButProviderFailureDoesNot(t *testing.T) {
	o := testOptions(t)
	var fetches atomic.Int32
	d := dependencies{
		fetch: func(context.Context, string, int) ([]proxyfetch.Endpoint, error) {
			fetches.Add(1)
			return fakeEndpoints(2), nil
		},
		visit: func(context.Context, proxyfetch.Endpoint, string, func(string), proxyfetch.VisitOptions) (int, proxyfetch.Timing, error) {
			return 0, proxyfetch.Timing{}, &proxyfetch.Error{Code: "connection_closed", Message: "connection closed"}
		},
	}
	r, exit := execute(context.Background(), o, "PRIVATE_KEY", d)
	if exit != 0 || !r.DiagnosticFinished || r.ModeSummaries[proxyfetch.StatusOnly].Failures != 4 || r.Paired.BothSucceeded != 0 || r.Paired.ExcludedPairs != 4 {
		t.Fatal("finished diagnostic incorrectly requires all requests successful")
	}
	d.fetch = func(context.Context, string, int) ([]proxyfetch.Endpoint, error) {
		return nil, errors.New("PRIVATE_KEY http://provider.invalid/?secret=PRIVATE_KEY")
	}
	r, exit = execute(context.Background(), o, "PRIVATE_KEY", d)
	if exit != 1 || r.Status != "provider_failed" || r.DiagnosticFinished || r.ProviderFetches != 1 {
		t.Fatal("provider failure should stop without retry")
	}
	data, _ := json.Marshal(r)
	if strings.Contains(string(data), "PRIVATE_KEY") || strings.Contains(string(data), "provider.invalid") {
		t.Fatal("provider error leaked sensitive details")
	}
	d.fetch = func(context.Context, string, int) ([]proxyfetch.Endpoint, error) { return fakeEndpoints(1), nil }
	r, exit = execute(context.Background(), o, "PRIVATE_KEY", d)
	if exit != 1 || r.Batches[0].ErrorCode != "provider_count_mismatch" {
		t.Fatal("short provider batch should not auto-refill")
	}
}

func TestPairingExcludesFailuresAndCountsDuplicateEndpointSlots(t *testing.T) {
	rounds := []roundResult{{Tasks: []taskResult{{Batch: "A", Slot: 1, Endpoint: "same", Mode: proxyfetch.StatusOnly, Status: "succeeded"}, {Batch: "A", Slot: 2, Endpoint: "same", Mode: proxyfetch.StatusOnly, Status: "failed", ErrorCode: "timeout"}}}, {Tasks: []taskResult{{Batch: "A", Slot: 1, Endpoint: "same", Mode: proxyfetch.SampleBody, Status: "succeeded", Timing: proxyfetch.Timing{TotalMS: 5}}, {Batch: "A", Slot: 2, Endpoint: "same", Mode: proxyfetch.SampleBody, Status: "succeeded"}}}}
	_, pairs := summarize(rounds)
	if pairs.BothSucceeded != 1 || pairs.ExcludedPairs != 1 || pairs.Pairs[0].Slot != 1 {
		t.Fatal("paired by endpoint string rather than assigned slot")
	}
	d := describe([]float64{1, 2, 3, 4})
	if *d.Median != 2.5 || *d.P95 != 4 {
		t.Fatalf("bad quantiles %+v", d)
	}
}

func TestHTTP429StopsAfterCompletedRoundWithoutNewFetch(t *testing.T) {
	o := testOptions(t)
	var fetches, visits atomic.Int32
	d := dependencies{
		fetch: func(context.Context, string, int) ([]proxyfetch.Endpoint, error) {
			fetches.Add(1)
			return fakeEndpoints(o.connections), nil
		},
		visit: func(context.Context, proxyfetch.Endpoint, string, func(string), proxyfetch.VisitOptions) (int, proxyfetch.Timing, error) {
			visits.Add(1)
			return 429, proxyfetch.Timing{HeadersMS: 1, TotalMS: 1}, &proxyfetch.Error{Code: "http_status", Message: "Target returned HTTP 429"}
		},
	}
	r, exit := execute(context.Background(), o, "PRIVATE_KEY", d)
	if exit != 0 || !r.DiagnosticFinished || r.Status != "stopped_rate_limited" || r.StopReason == "" {
		t.Fatalf("status=%s finished=%v reason=%q exit=%d", r.Status, r.DiagnosticFinished, r.StopReason, exit)
	}
	if fetches.Load() != 1 || r.ProviderFetches != 1 || visits.Load() != int32(o.connections) || len(r.Rounds) != 1 || len(r.Batches) != 1 {
		t.Fatalf("continued past429: fetches=%d visits=%d rounds=%d", fetches.Load(), visits.Load(), len(r.Rounds))
	}
	if r.ModeSummaries[proxyfetch.StatusOnly].Tasks != o.connections || r.ModeSummaries[proxyfetch.SampleBody].Tasks != 0 || r.Paired.BothSucceeded != 0 || r.Paired.ExcludedPairs != o.connections {
		t.Fatal("summary included unexecuted rounds")
	}
}
