package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"concurrentgo/internal/verifier"
)

const (
	attemptPasswordCanary  = "PASSWORD_CANARY_ATTEMPT_7f6d"
	attemptProxyUserCanary = "PROXY_USER_CANARY_ATTEMPT_8a2c"
	attemptProxyPassCanary = "PROXY_PASS_CANARY_ATTEMPT_9b3e"
	attemptProviderCanary  = "PROVIDER_URL_CANARY_ATTEMPT_1c4f"
)

func verificationAttemptProvider(t *testing.T, host string, port int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ip": host, "port": port, "username": attemptProxyUserCanary, "password": attemptProxyPassCanary,
		})
	}))
}

// verificationRotatingFailureProvider returns a fresh set of closed loopback
// endpoints on every call. Retry tests therefore prove that a rejected proxy
// is replaced instead of relying on the old behavior that recycled one failed
// endpoint.
func verificationRotatingFailureProvider(t *testing.T) *httptest.Server {
	t.Helper()
	var calls atomic.Int64
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		call := calls.Add(1) - 1
		rows := make([]map[string]any, 1000)
		for i := range rows {
			id := int(call)*1000 + i + 1
			rows[i] = map[string]any{"ip": "127.0.0.1", "port": 10000 + id%50000, "username": attemptProxyUserCanary, "password": attemptProxyPassCanary}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": rows})
	}))
}

func createVerificationAttemptRun(t *testing.T, provider string, root string, attempts int) (*Server, Snapshot) {
	t.Helper()
	s := New(Config{DeviceRoot: root, ProxySettingsPath: filepath.Join(root, "settings", "proxy.json")})
	payload, err := json.Marshal(map[string]any{
		"mode":          "account_verification",
		"proxy_api_url": provider + "?token=" + attemptProviderCanary,
		"accounts":      []string{"attempt-fixture@example.test----" + attemptPasswordCanary},
		"concurrency":   1, "max_attempts": attempts, "timeout_seconds": 30,
		"anisette_proxy": true, "device_max_uses": 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	w := request(t, s.Handler(), http.MethodPost, "/api/runs", string(payload))
	if w.Code != http.StatusAccepted {
		t.Fatalf("create=%d body=%s", w.Code, w.Body.String())
	}
	var initial Snapshot
	if err := json.Unmarshal(w.Body.Bytes(), &initial); err != nil {
		t.Fatal(err)
	}
	return s, initial
}

func readVerificationAttemptJSONL(t *testing.T, path string) []map[string]any {
	t.Helper()
	q, err := openVerificationQueue(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	defer q.db.Close()
	var records []map[string]any
	rows, err := q.db.Query(`SELECT attempt_history,total_elapsed_ms,verification_kind,verification_stage FROM verification_tasks ORDER BY job_id,seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var history []byte
		var total int64
		var kind, stage string
		if err := rows.Scan(&history, &total, &kind, &stage); err != nil {
			t.Fatal(err)
		}
		var attempts any
		if len(history) > 0 {
			if err := json.Unmarshal(history, &attempts); err != nil {
				t.Fatal(err)
			}
		}
		records = append(records, map[string]any{"attempt_history": attempts, "total_ms": float64(total), "kind": kind, "stage": stage})
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return records
}

func assertNoAttemptCanaries(t *testing.T, label string, data []byte) {
	t.Helper()
	for _, canary := range []string{attemptPasswordCanary, attemptProxyUserCanary, attemptProxyPassCanary, attemptProviderCanary} {
		if strings.Contains(string(data), canary) {
			t.Fatalf("%s leaked %s", label, canary)
		}
	}
}

func TestVerificationAttemptThreeAttemptsHistoryJSONLAndNoLeak(t *testing.T) {
	provider := verificationRotatingFailureProvider(t) // closed loopback ports: no external traffic
	defer provider.Close()
	root := t.TempDir()
	s, initial := createVerificationAttemptRun(t, provider.URL, root, 3)
	final := awaitRun(t, s, initial.ID)
	if final.Completed != 1 || final.Failed != 1 || final.Canceled != 0 {
		t.Fatalf("counts=%+v", final)
	}
	task := final.Tasks[0]
	if task.Attempt != 3 || len(task.VerificationAttempts) != 3 {
		t.Fatalf("attempts=%d history=%+v", task.Attempt, task.VerificationAttempts)
	}
	wantRelations := []string{"first", "changed", "changed"}
	wantDecisions := []string{"retry_reacquire_proxy", "retry_reacquire_proxy", "exhausted"}
	var sum int64
	for i, attempt := range task.VerificationAttempts {
		if attempt.Attempt != i+1 || attempt.Kind != "anisette" || attempt.Stage != "register" || attempt.ProxyAction != "reacquired" || attempt.ProxyRelation != wantRelations[i] || attempt.Decision != wantDecisions[i] {
			t.Fatalf("attempt[%d]=%+v", i, attempt)
		}
		if attempt.AttemptMS < 0 || attempt.CheckMS != 0 {
			t.Fatalf("timing[%d]=%+v", i, attempt)
		}
		if attempt.DiagnosticCode != "device_registration_connection_refused" {
			t.Fatalf("diagnostic[%d]=%+v", i, attempt)
		}
		sum += attempt.AttemptMS
	}
	if final.VerificationDiagnostics["device_registration_connection_refused"] != 3 {
		t.Fatalf("diagnostic aggregate=%+v", final.VerificationDiagnostics)
	}
	if task.TotalElapsedMS < sum {
		t.Fatalf("total_ms=%d < attempt sum=%d", task.TotalElapsedMS, sum)
	}
	snapshotJSON, _ := json.Marshal(final)
	assertNoAttemptCanaries(t, "snapshot", snapshotJSON)
	records := readVerificationAttemptJSONL(t, taskResultPath(final))
	if len(records) != 1 {
		t.Fatalf("jsonl records=%d", len(records))
	}
	persisted, _ := json.Marshal(records[0])
	assertNoAttemptCanaries(t, "jsonl", persisted)
	var persistedHistory []VerificationAttempt
	rawHistory, _ := json.Marshal(records[0]["attempt_history"])
	if err := json.Unmarshal(rawHistory, &persistedHistory); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(persistedHistory, task.VerificationAttempts) {
		t.Fatalf("jsonl history mismatch\napi=%+v\njsonl=%+v", task.VerificationAttempts, persistedHistory)
	}
	if got := int64(records[0]["total_ms"].(float64)); got != task.TotalElapsedMS {
		t.Fatalf("jsonl total_ms=%d api=%d", got, task.TotalElapsedMS)
	}
	if records[0]["kind"] != task.VerificationKind || records[0]["stage"] != task.VerificationStage {
		t.Fatalf("final diagnostic mismatch: %+v vs %+v", records[0], task)
	}
	t.Logf("THREE_HISTORY relations=%v actions=%v decisions=%v total_ms=%d sum_attempt_ms=%d", wantRelations, []string{"reacquired", "reacquired", "reacquired"}, wantDecisions, task.TotalElapsedMS, sum)
}

func TestVerificationDiagnosticsAggregateAtOneHundredConcurrency(t *testing.T) {
	provider := verificationRotatingFailureProvider(t)
	defer provider.Close()
	root := t.TempDir()
	s := New(Config{DeviceRoot: root, ProxySettingsPath: filepath.Join(root, "settings", "proxy.json")})
	accounts := make([]string, 100)
	for i := range accounts {
		accounts[i] = fmt.Sprintf("diagnostic-%03d@example.test----%s", i, attemptPasswordCanary)
	}
	payload, err := json.Marshal(map[string]any{
		"mode": "account_verification", "proxy_api_url": provider.URL,
		"accounts": accounts, "concurrency": 100, "max_attempts": 3,
		"timeout_seconds": 5, "anisette_proxy": true, "device_max_uses": 30,
	})
	if err != nil {
		t.Fatal(err)
	}
	w := request(t, s.Handler(), http.MethodPost, "/api/runs", string(payload))
	if w.Code != http.StatusAccepted {
		t.Fatalf("create=%d body=%s", w.Code, w.Body.String())
	}
	var initial Snapshot
	if err := json.Unmarshal(w.Body.Bytes(), &initial); err != nil {
		t.Fatal(err)
	}
	final := awaitRun(t, s, initial.ID)
	if final.Completed != 100 || final.Failed != 100 || final.VerificationDiagnostics["device_registration_connection_refused"] != 300 || final.VerificationDiagnostics["device_registration_failed"] != 0 {
		t.Fatalf("completed=%d failed=%d diagnostics=%+v", final.Completed, final.Failed, final.VerificationDiagnostics)
	}
	data, _ := json.Marshal(final)
	assertNoAttemptCanaries(t, "100-concurrency snapshot", data)
	t.Logf("DIAGNOSTIC_100 completed=%d failed=%d device_registration_connection_refused=%d", final.Completed, final.Failed, final.VerificationDiagnostics["device_registration_connection_refused"])
}

func TestVerificationOneProcessThousandConcurrencyHasNoGenericOtherOrRegistrationStorm(t *testing.T) {
	provider := verificationAttemptProvider(t, "127.0.0.1", 1)
	defer provider.Close()
	root := t.TempDir()
	seed, err := verifier.NewPool(verifier.Config{Root: root, Origin: verifier.DefaultOrigin, Capacity: 10, Mock: true})
	if err != nil {
		t.Fatal(err)
	}
	for range 10 {
		lease, registerErr := seed.Register(context.Background(), nil)
		if registerErr != nil {
			t.Fatal(registerErr)
		}
		lease.Close()
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	s := New(Config{DeviceRoot: root, ProxySettingsPath: filepath.Join(root, "settings", "proxy.json"), VerificationMock: true})
	accounts := make([]string, 1000)
	for i := range accounts {
		accounts[i] = fmt.Sprintf("accept-%04d@example.test----secret", i)
	}
	payload, err := json.Marshal(map[string]any{
		"mode": "account_verification", "proxy_api_url": provider.URL,
		"accounts": accounts, "concurrency": 1000, "max_attempts": 3,
		"timeout_seconds": 5, "device_max_uses": 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	w := request(t, s.Handler(), http.MethodPost, "/api/runs", string(payload))
	if w.Code != http.StatusAccepted {
		t.Fatalf("create=%d body=%s", w.Code, w.Body.String())
	}
	var initial Snapshot
	if err := json.Unmarshal(w.Body.Bytes(), &initial); err != nil {
		t.Fatal(err)
	}
	final := awaitRun(t, s, initial.ID)
	if final.Completed != 1000 || final.Succeeded != 1000 || final.Failed != 0 || final.Canceled != 0 || final.VerificationStatus["valid"] != 1000 {
		t.Fatalf("counts completed=%d succeeded=%d failed=%d canceled=%d statuses=%+v", final.Completed, final.Succeeded, final.Failed, final.Canceled, final.VerificationStatus)
	}
	if len(final.VerificationDiagnostics) != 0 || final.RegisterErrors != 0 || final.DeviceRegisterWorkers != 1000 || final.DeviceRegistered != 1000 || final.DeviceIdle != 1000 || final.DeviceInUse != 0 {
		t.Fatalf("diagnostics=%+v register_errors=%d workers=%d peak_registering=%d registered=%d idle=%d in_use=%d", final.VerificationDiagnostics, final.RegisterErrors, final.DeviceRegisterWorkers, final.PeakDeviceRegistering, final.DeviceRegistered, final.DeviceIdle, final.DeviceInUse)
	}
	t.Logf("ACCEPT_1000 completed=%d succeeded=%d other=%d register_workers=%d peak_registering=%d diagnostics=%d", final.Completed, final.Succeeded, final.Failed, final.DeviceRegisterWorkers, final.PeakDeviceRegistering, len(final.VerificationDiagnostics))
}

func taskResultPath(s Snapshot) string { return s.ResultFile }

func TestVerificationAttemptChangedRelationRoundTripAndSnapshotIsolation(t *testing.T) {
	ec := -1
	history := []VerificationAttempt{
		{Attempt: 1, Status: "error", Kind: "network", Stage: "init", AttemptMS: 4, CheckMS: 3, ProxyAction: "reacquired", ProxyRelation: "first", Decision: "retry_reacquire_proxy"},
		{Attempt: 2, Status: "error", Kind: "network", Stage: "init", AttemptMS: 5, CheckMS: 4, ProxyAction: "reacquired", ProxyRelation: "changed", Decision: "exhausted", AppleEC: &ec},
	}
	r := &Run{state: Snapshot{Mode: AccountVerificationMode, Tasks: []Task{{ID: 1, Status: "queued"}}, VerificationStatus: map[string]int{}}}
	row := verifierRow{Email: "safe-label@example.test", Status: "error", Kind: "network", Stage: "init", Attempts: 2, TotalMS: 11, EC: &ec, AttemptHistory: history}
	r.applyVerificationIndex(0, row)
	first := r.snapshot()
	if first.Tasks[0].VerificationAttempts[1].ProxyRelation != "changed" || first.Tasks[0].VerificationAttempts[1].ProxyAction != "reacquired" || first.Tasks[0].TotalElapsedMS != 11 {
		t.Fatalf("roundtrip=%+v", first.Tasks[0])
	}
	first.Tasks[0].VerificationAttempts[1].ProxyRelation = "mutated"
	if got := r.snapshot().Tasks[0].VerificationAttempts[1].ProxyRelation; got != "changed" {
		t.Fatalf("snapshot aliases history: %q", got)
	}
	t.Log("CHANGED_RELATION preserved; snapshot history is isolated")
}

func TestVerificationCancellationDuringDevicePreparationDoesNotClaimAccount(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan struct{}, 1)
	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		accepted <- struct{}{}
		_, _ = io.Copy(io.Discard, conn) // hold SOCKS negotiation until cancellation closes it
	}()
	addr := listener.Addr().(*net.TCPAddr)
	provider := verificationAttemptProvider(t, addr.IP.String(), addr.Port)
	defer provider.Close()
	root := t.TempDir()
	s, initial := createVerificationAttemptRun(t, provider.URL, root, 3)
	select {
	case <-accepted:
	case <-time.After(2 * time.Second):
		t.Fatal("proxy was not reached")
	}
	w := request(t, s.Handler(), http.MethodPost, "/api/runs/"+initial.ID+"/cancel", "")
	if w.Code != http.StatusAccepted {
		t.Fatalf("cancel=%d body=%s", w.Code, w.Body.String())
	}
	final := awaitRun(t, s, initial.ID)
	if final.Status != "canceled" || final.Completed != 1 || final.Canceled != 1 || final.Failed != 0 {
		t.Fatalf("cancel counts=%+v", final)
	}
	task := final.Tasks[0]
	if task.Status != "canceled" || task.Attempt != 0 || len(task.VerificationAttempts) != 0 {
		t.Fatalf("cancel task=%+v", task)
	}
	data, _ := json.Marshal(final)
	assertNoAttemptCanaries(t, "canceled snapshot", data)
	select {
	case <-peerDone:
	case <-time.After(time.Second):
		t.Fatal("canceled SOCKS connection remained open")
	}
	t.Logf("CANCEL_DEVICE_PREP attempts=%d failed=%d canceled=%d", task.Attempt, final.Failed, final.Canceled)
}

func TestVerificationAttemptDecisionMatrix(t *testing.T) {
	cases := []struct {
		status, kind string
		n, max       int
		reacquire    bool
		want         string
	}{
		{"error", "network", 1, 3, true, "retry_reacquire_proxy"},
		{"error", "protocol", 1, 3, false, "retry_same_proxy"},
		{"error", "network", 3, 3, true, "exhausted"},
		{"valid", "", 1, 3, false, "conclusive"},
		{"canceled", "canceled", 1, 3, false, "canceled"},
	}
	for _, tc := range cases {
		got := verificationAttemptDecision(verifierResult(tc.status, tc.kind), tc.n, tc.max, tc.reacquire)
		if got != tc.want {
			t.Fatalf("%+v got=%q", tc, got)
		}
	}
	t.Log("DECISIONS same/reacquire/exhausted/conclusive/canceled verified")
}

func TestVerificationReacquiresProxyForAppleEC22421(t *testing.T) {
	for _, ec := range []int{22421, -22421} {
		result := verifier.Result{Status: "error", Kind: "protocol", AppleEC: &ec}
		if !verificationReacquiresProxy(result) {
			t.Fatalf("ec=%d did not request a new proxy lease", ec)
		}
		if !verificationInvalidatesHeaders(result) {
			t.Fatalf("ec=%d did not invalidate public headers", ec)
		}
		if got := finalizeVerificationAttempts(result, 2, 3); got.Status != "error" {
			t.Fatalf("ec=%d finalized before retry exhaustion: %+v", ec, got)
		}
		if got := finalizeVerificationAttempts(result, 3, 3); got.Status != "timeout" || got.Kind != "timeout" {
			t.Fatalf("ec=%d exhausted result=%+v", ec, got)
		}
		conclusive := verifier.Result{Status: "wrong_password", AppleEC: &ec}
		if verificationReacquiresProxy(conclusive) || finalizeVerificationAttempts(conclusive, 3, 3).Status != "wrong_password" {
			t.Fatalf("ec=%d explicit password verdict was overwritten", ec)
		}
	}
}

func verifierResult(status, kind string) verifier.Result {
	return verifier.Result{Status: status, Kind: kind}
}

func TestVerificationAttemptCancellationJSONLConsistencyRepeated(t *testing.T) {
	missing := 0
	const rounds = 24
	for i := 0; i < rounds; i++ {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		accepted := make(chan struct{}, 1)
		peerDone := make(chan struct{})
		go func() {
			defer close(peerDone)
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			accepted <- struct{}{}
			_, _ = io.Copy(io.Discard, conn)
		}()
		addr := listener.Addr().(*net.TCPAddr)
		provider := verificationAttemptProvider(t, addr.IP.String(), addr.Port)
		root := t.TempDir()
		s, initial := createVerificationAttemptRun(t, provider.URL, root, 3)
		select {
		case <-accepted:
		case <-time.After(2 * time.Second):
			t.Fatal("proxy was not reached")
		}
		request(t, s.Handler(), http.MethodPost, "/api/runs/"+initial.ID+"/cancel", "")
		final := awaitRun(t, s, initial.ID)
		records := readVerificationAttemptJSONL(t, final.ResultFile)
		if len(records) == 0 {
			missing++
		}
		if len(records) > 1 {
			t.Fatalf("round %d records=%d", i, len(records))
		}
		provider.Close()
		listener.Close()
		select {
		case <-peerDone:
		case <-time.After(time.Second):
			t.Fatal("peer remained open")
		}
	}
	t.Logf("CANCEL_JSONL rounds=%d missing=%d", rounds, missing)
	if missing != 0 {
		t.Fatalf("canceled rows missing from JSONL in %d/%d runs", missing, rounds)
	}
}
