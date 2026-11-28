package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func request(t *testing.T, h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}
func awaitRun(t *testing.T, s *Server, id string) Snapshot {
	t.Helper()
	r := s.lookup(id)
	select {
	case <-r.done:
	case <-time.After(5 * time.Second):
		t.Fatal("run timed out")
	}
	return r.snapshot()
}
func TestValidationAndSameOrigin(t *testing.T) {
	s := New(Config{})
	h := s.Handler()
	cases := []string{`{}`, `{"proxy_api_url":"ftp://example.com"}`, `{"proxy_api_url":"socks5://localhost:1080","total":1000,"concurrency":2001}`, `{"proxy_api_url":"socks5://localhost:1080","target_url":"https://u:p@example.com/"}`, `{} {}`}
	for _, v := range cases {
		if w := request(t, h, "POST", "/api/runs", v); w.Code != 400 {
			t.Fatalf("%s: %d", v, w.Code)
		}
	}
	r := httptest.NewRequest("POST", "http://localhost/api/runs", strings.NewReader(`{}`))
	r.Header.Set("Origin", "http://evil.test")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatalf("cross origin: %d", w.Code)
	}
	if w := request(t, h, "GET", "/api/config", ""); w.Code != 200 || strings.Contains(w.Body.String(), "password") {
		t.Fatalf("config unsafe: %s", w.Body.String())
	}
}
func TestPrefetchFailureCountsEveryTask(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "PRIVATE-UPSTREAM-SECRET", 502) }))
	defer provider.Close()
	s := New(Config{})
	body := fmt.Sprintf(`{"proxy_api_url":%q,"total":100,"concurrency":100,"max_attempts":1}`, provider.URL)
	w := request(t, s.Handler(), "POST", "/api/runs", body)
	if w.Code != 202 {
		t.Fatal(w.Body.String())
	}
	var initial Snapshot
	_ = json.Unmarshal(w.Body.Bytes(), &initial)
	final := awaitRun(t, s, initial.ID)
	if final.Failed != 100 || final.Completed != 100 || final.Active != 0 || final.Status != "completed" {
		t.Fatalf("counts: %+v", final)
	}
	for _, task := range final.Tasks {
		if task.ErrorCode != "proxy_fetch" || task.Status != "failed" || strings.Contains(task.Error, "SECRET") {
			t.Fatalf("bad task: %+v", task)
		}
	}
}
func TestCancelPrefetchAndShutdown(t *testing.T) {
	entered := make(chan struct{}, 1)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer provider.Close()
	s := New(Config{})
	body := fmt.Sprintf(`{"proxy_api_url":%q,"total":1000,"concurrency":1000}`, provider.URL)
	w := request(t, s.Handler(), "POST", "/api/runs", body)
	var initial Snapshot
	_ = json.Unmarshal(w.Body.Bytes(), &initial)
	<-entered
	if again := request(t, s.Handler(), "POST", "/api/runs", body); again.Code != 409 {
		t.Fatal("accepted overlapping run")
	}
	request(t, s.Handler(), "POST", "/api/runs/"+initial.ID+"/cancel", "")
	final := awaitRun(t, s, initial.ID)
	if final.Canceled != 1000 || final.Completed != 1000 || final.Status != "canceled" {
		t.Fatalf("cancel counts: %+v", final)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if w := request(t, s.Handler(), "POST", "/api/runs", body); w.Code != 503 {
		t.Fatal("accepted run after shutdown")
	}
}
func TestSnapshotOwnsSlices(t *testing.T) {
	r := &Run{state: Snapshot{Tasks: []Task{{Attempts: []Attempt{{Attempt: 1}}}}}}
	a := r.snapshot()
	a.Tasks[0].Attempts[0].Attempt = 99
	if r.snapshot().Tasks[0].Attempts[0].Attempt != 1 {
		t.Fatal("snapshot aliases internal memory")
	}
}

func TestProxyPoolReuseDoesNotRefetchOnRetries(t *testing.T) {
	var count atomic.Int64
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { count.Add(1); fmt.Fprintln(w, "127.0.0.1:1") }))
	defer provider.Close()
	s := New(Config{})
	body := fmt.Sprintf(`{"proxy_api_url":%q,"proxy_count":1,"total":20,"concurrency":20,"max_attempts":2,"timeout_seconds":1}`, provider.URL)
	w := request(t, s.Handler(), "POST", "/api/runs", body)
	var initial Snapshot
	_ = json.Unmarshal(w.Body.Bytes(), &initial)
	final := awaitRun(t, s, initial.ID)
	if final.ProxyCount != 1 || final.ProxyFetches != 1 || count.Load() != 1 || final.Completed != 20 || final.Failed != 20 {
		t.Fatalf("bad reuse counters: fetch=%d pool=%d completed=%d", final.ProxyFetches, final.ProxyCount, final.Completed)
	}
	for _, task := range final.Tasks {
		if task.Attempt != 2 || len(task.Attempts) != 2 {
			t.Fatalf("retry history missing %+v", task)
		}
	}
	if final.FirstWaveSize != 20 || final.FirstWaveStarted != 20 || final.StartSpreadMS < 0 {
		t.Fatal("invalid first-wave barrier metrics")
	}
	if final.Resources.Samples < 2 {
		t.Fatal("CPU final sample missing")
	}
}

func TestProxyLeaseExpiresWithoutRefetch(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		c, e := listener.Accept()
		if e != nil {
			return
		}
		defer c.Close()
		_, _ = io.Copy(io.Discard, c)
	}()
	var calls atomic.Int64
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); fmt.Fprintln(w, listener.Addr().String()) }))
	defer provider.Close()
	s := New(Config{})
	body := fmt.Sprintf(`{"proxy_api_url":%q,"total":2,"concurrency":1,"proxy_count":1,"proxy_ttl_seconds":1,"timeout_seconds":3,"max_attempts":3}`, provider.URL)
	w := request(t, s.Handler(), "POST", "/api/runs", body)
	if w.Code != 202 {
		t.Fatal(w.Body.String())
	}
	var initial Snapshot
	_ = json.Unmarshal(w.Body.Bytes(), &initial)
	final := awaitRun(t, s, initial.ID)
	if final.Failed != 2 || calls.Load() != 1 {
		t.Fatalf("expiry unexpectedly refetched or lost tasks: failed=%d calls=%d", final.Failed, calls.Load())
	}
	for _, task := range final.Tasks {
		if task.ErrorCode != "proxy_expired" || task.Attempt != 1 {
			t.Fatalf("wrong lease result %+v", task)
		}
	}
	select {
	case <-peerDone:
	case <-time.After(time.Second):
		t.Fatal("expired lease leaked SOCKS socket")
	}
}

func TestResponseModeValidationAndSnapshots(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode string
		want string
	}{
		{name: "default", want: "status_only"},
		{name: "explicit_status_only", mode: "status_only", want: "status_only"},
		{name: "explicit_sample_body", mode: "sample_body", want: "sample_body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "fixture provider failure", http.StatusBadGateway)
			}))
			defer provider.Close()
			s := New(Config{})
			payload := map[string]any{"proxy_api_url": provider.URL, "total": 1, "concurrency": 1, "proxy_count": 1, "max_attempts": 1}
			if tc.mode != "" {
				payload["response_mode"] = tc.mode
			}
			body, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			w := request(t, s.Handler(), "POST", "/api/runs", string(body))
			if w.Code != http.StatusAccepted {
				t.Fatalf("create status=%d body=%s", w.Code, w.Body.String())
			}
			var initial Snapshot
			if err := json.Unmarshal(w.Body.Bytes(), &initial); err != nil {
				t.Fatal(err)
			}
			if initial.ResponseMode != tc.want {
				t.Fatalf("initial response_mode=%q want=%q", initial.ResponseMode, tc.want)
			}
			final := awaitRun(t, s, initial.ID)
			if final.ResponseMode != tc.want || final.Failed != 1 || final.Completed != 1 {
				t.Fatalf("final mode=%q failed=%d completed=%d", final.ResponseMode, final.Failed, final.Completed)
			}
			get := request(t, s.Handler(), "GET", "/api/runs/"+initial.ID, "")
			var published Snapshot
			if get.Code != http.StatusOK || json.Unmarshal(get.Body.Bytes(), &published) != nil || published.ResponseMode != tc.want {
				t.Fatalf("published snapshot: %s", get.Body.String())
			}
		})
	}
}

func TestResponseModeRejectsUnknownValueAndConfigDefault(t *testing.T) {
	s := New(Config{})
	w := request(t, s.Handler(), "POST", "/api/runs", `{"proxy_api_url":"socks5://127.0.0.1:1","total":1,"concurrency":1,"response_mode":"download_everything"}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "response_mode") {
		t.Fatalf("invalid mode accepted: status=%d body=%s", w.Code, w.Body.String())
	}
	if len(s.runs) != 0 {
		t.Fatal("invalid mode created a run")
	}
	config := request(t, s.Handler(), "GET", "/api/config", "")
	var values map[string]any
	if config.Code != http.StatusOK || json.Unmarshal(config.Body.Bytes(), &values) != nil || values["default_response_mode"] != "status_only" {
		t.Fatalf("config default missing: %s", config.Body.String())
	}
}

func TestNetworkDiagnosticsSnapshotFlag(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "fixture provider failure", http.StatusBadGateway)
	}))
	defer provider.Close()
	for _, tc := range []struct {
		name    string
		include bool
		enabled bool
	}{
		{name: "default_disabled"},
		{name: "explicit_disabled", include: true},
		{name: "explicit_enabled", include: true, enabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(Config{})
			payload := map[string]any{"proxy_api_url": provider.URL, "total": 1, "concurrency": 1, "proxy_count": 1, "max_attempts": 1, "response_mode": "sample_body"}
			if tc.include {
				payload["network_diagnostics"] = tc.enabled
			}
			body, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			w := request(t, s.Handler(), "POST", "/api/runs", string(body))
			if w.Code != http.StatusAccepted {
				t.Fatalf("create status=%d body=%s", w.Code, w.Body.String())
			}
			var initial Snapshot
			var fields map[string]any
			if json.Unmarshal(w.Body.Bytes(), &initial) != nil || json.Unmarshal(w.Body.Bytes(), &fields) != nil {
				t.Fatal("invalid create snapshot")
			}
			if initial.NetworkDiagnostics != tc.enabled || fields["network_diagnostics"] != tc.enabled {
				t.Fatalf("initial diagnostic flag: %+v", fields)
			}
			if initial.ResponseMode != "sample_body" || initial.Total != 1 || initial.Concurrency != 1 {
				t.Fatal("diagnostics changed existing request parameters")
			}
			final := awaitRun(t, s, initial.ID)
			if final.NetworkDiagnostics != tc.enabled || final.ResponseMode != "sample_body" || final.Completed != 1 || final.Failed != 1 {
				t.Fatalf("final diagnostic flag=%t mode=%s completed=%d failed=%d", final.NetworkDiagnostics, final.ResponseMode, final.Completed, final.Failed)
			}
			get := request(t, s.Handler(), "GET", "/api/runs/"+initial.ID, "")
			var published map[string]any
			if get.Code != http.StatusOK || json.Unmarshal(get.Body.Bytes(), &published) != nil || published["network_diagnostics"] != tc.enabled {
				t.Fatalf("published diagnostic flag: %s", get.Body.String())
			}
		})
	}
}
