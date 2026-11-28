package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestVerificationQueueTenThousandRowsArePagedAndRecoverable(t *testing.T) {
	root := t.TempDir()
	q, err := openVerificationQueue(root)
	if err != nil {
		t.Fatal(err)
	}
	defer q.db.Close()
	req := Request{Mode: AccountVerificationMode, Concurrency: 64, TimeoutSeconds: 1, MaxAttempts: 1, HeaderMaxUses: 100, ProxyTTLSeconds: 60}
	if err := q.createJob("large-fixture", req, "importing"); err != nil {
		t.Fatal(err)
	}
	const passwordCanary = "QUEUE_PASSWORD_CANARY_82d1"
	var input strings.Builder
	for i := 1; i <= 10_000; i++ {
		fmt.Fprintf(&input, "fixture-%05d@example.test----%s-%05d\n", i, passwordCanary, i)
	}
	total, err := q.importReader(context.Background(), "large-fixture", strings.NewReader(input.String()))
	if err != nil || total != 10_000 {
		t.Fatalf("import total=%d err=%v", total, err)
	}
	if err := q.activateJob("large-fixture", req, total); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(q.path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("database mode=%v err=%v", info.Mode().Perm(), err)
	}
	run := &Run{state: Snapshot{ID: "large-fixture", Status: "running", Total: total, VerificationStatus: map[string]int{}}, queue: q}
	snapshot := run.snapshot()
	if !snapshot.TaskPaged || snapshot.TaskCount != 10_000 || len(snapshot.Tasks) != 50 {
		t.Fatalf("paged=%t count=%d rows=%d", snapshot.TaskPaged, snapshot.TaskCount, len(snapshot.Tasks))
	}
	claimed, err := q.claimBatch(context.Background(), "large-fixture", 123)
	if err != nil || len(claimed) != 123 || claimed[0].Password != passwordCanary+"-00001" {
		t.Fatalf("claim rows=%d first=%+v err=%v", len(claimed), claimed[0], err)
	}
	if err := q.completeBatch(context.Background(), "large-fixture", []queuedVerificationResult{{Seq: claimed[0].Seq, Row: verifierRow{Email: claimed[0].Email, Status: "valid", HTTP: 200, Attempts: 1, AttemptHistory: []VerificationAttempt{{Attempt: 1, DiagnosticCode: "apple_ec_0"}}}}}); err != nil {
		t.Fatal(err)
	}
	summary, err := q.summary("large-fixture")
	if err != nil || summary.VerificationDiagnostics["apple_ec_0"] != 1 {
		t.Fatalf("diagnostic summary=%+v err=%v", summary.VerificationDiagnostics, err)
	}
	var passwordBytes int
	if err := q.db.QueryRow(`SELECT length(password) FROM verification_tasks WHERE job_id=? AND seq=1`, "large-fixture").Scan(&passwordBytes); err != nil || passwordBytes != 0 {
		t.Fatalf("terminal password bytes=%d err=%v", passwordBytes, err)
	}
	filtered, count, err := q.listTasks("large-fixture", 0, 50, "succeeded", "")
	if err != nil || count != 1 || len(filtered) != 1 || filtered[0].VerificationStatus != "valid" {
		t.Fatalf("filtered count=%d rows=%+v err=%v", count, filtered, err)
	}
	if err := q.recoverJob("large-fixture"); err != nil {
		t.Fatal(err)
	}
	var running int
	if err := q.db.QueryRow(`SELECT COUNT(*) FROM verification_tasks WHERE job_id=? AND status='running'`, "large-fixture").Scan(&running); err != nil || running != 0 {
		t.Fatalf("running after recovery=%d err=%v", running, err)
	}
	t.Logf("QUEUE_STORAGE rows=%d page_rows=%d claimed=%d terminal_password_bytes=%d db=%s", total, len(snapshot.Tasks), len(claimed), passwordBytes, q.path)
}

func TestVerificationStreamingImportRunsWithServerSidePagination(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintln(w, "127.0.0.1:1")
	}))
	defer provider.Close()
	s := New(Config{DeviceRoot: filepath.Join(t.TempDir(), "devices"), VerificationMock: true})
	config, _ := json.Marshal(map[string]any{
		"mode": AccountVerificationMode, "proxy_api_url": provider.URL,
		"concurrency": 32, "timeout_seconds": 1, "max_attempts": 1,
	})
	created := request(t, s.Handler(), http.MethodPost, "/api/verification-jobs", string(config))
	if created.Code != http.StatusCreated {
		t.Fatalf("create=%d body=%s", created.Code, created.Body.String())
	}
	var initial Snapshot
	if err := json.Unmarshal(created.Body.Bytes(), &initial); err != nil {
		t.Fatal(err)
	}
	if initial.Status != "importing" || initial.UploadURL == "" {
		t.Fatalf("initial=%+v", initial)
	}
	var upload strings.Builder
	for i := 1; i <= 200; i++ {
		fmt.Fprintf(&upload, "stream-%03d@example.test----stream-secret-%03d\n", i, i)
	}
	req := httptest.NewRequest(http.MethodPut, initial.UploadURL, strings.NewReader(upload.String()))
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("upload=%d body=%s", w.Code, w.Body.String())
	}
	final := awaitRun(t, s, initial.ID)
	if final.Total != 200 || final.Completed != 200 || final.Succeeded != 200 || len(final.Tasks) != 50 || !final.TaskPaged {
		t.Fatalf("final total=%d completed=%d succeeded=%d page=%d paged=%t", final.Total, final.Completed, final.Succeeded, len(final.Tasks), final.TaskPaged)
	}
	page := request(t, s.Handler(), http.MethodGet, "/api/runs/"+initial.ID+"?offset=34&limit=17&filter=succeeded", "")
	var snapshot Snapshot
	if page.Code != http.StatusOK || json.Unmarshal(page.Body.Bytes(), &snapshot) != nil {
		t.Fatalf("page=%d body=%s", page.Code, page.Body.String())
	}
	if snapshot.TaskCount != 200 || snapshot.TaskOffset != 34 || snapshot.TaskLimit != 17 || len(snapshot.Tasks) != 17 || snapshot.Tasks[0].ID != 35 {
		t.Fatalf("page metadata count=%d offset=%d limit=%d rows=%d first=%d", snapshot.TaskCount, snapshot.TaskOffset, snapshot.TaskLimit, len(snapshot.Tasks), snapshot.Tasks[0].ID)
	}
	t.Logf("STREAM_E2E total=%d concurrency=%d completed=%d succeeded=%d page_count=%d page_rows=%d first_seq=%d", final.Total, final.Concurrency, final.Completed, final.Succeeded, snapshot.TaskCount, len(snapshot.Tasks), snapshot.Tasks[0].ID)
}

func TestVerificationWebStreamsSelectedFilesInsteadOfReadingThemWhole(t *testing.T) {
	app, err := assets.ReadFile("web/app.js")
	if err != nil {
		t.Fatal(err)
	}
	text := string(app)
	for _, marker := range []string{"file.slice(0, 128 * 1024).text()", "/api/verification-jobs", "timeoutMs: 0", "new URLSearchParams({offset:"} {
		if !strings.Contains(text, marker) {
			t.Fatalf("missing streaming UI marker %q", marker)
		}
	}
	if strings.Contains(text, "file.text()") {
		t.Fatal("browser still reads the complete account file into memory")
	}
}

func TestUploadedAccountFilePersistsAndCanBeReused(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintln(w, "127.0.0.1:1")
	}))
	defer provider.Close()
	root := filepath.Join(t.TempDir(), "devices")
	s := New(Config{DeviceRoot: root, VerificationMock: true})
	config, _ := json.Marshal(map[string]any{
		"mode": AccountVerificationMode, "proxy_api_url": provider.URL,
		"concurrency": 100, "timeout_seconds": 1, "max_attempts": 1,
	})
	created := request(t, s.Handler(), http.MethodPost, "/api/verification-jobs", string(config))
	if created.Code != http.StatusCreated {
		t.Fatalf("create=%d body=%s", created.Code, created.Body.String())
	}
	var initial Snapshot
	if err := json.Unmarshal(created.Body.Bytes(), &initial); err != nil {
		t.Fatal(err)
	}
	var upload strings.Builder
	for i := 1; i <= 100; i++ {
		fmt.Fprintf(&upload, "saved-%03d@example.test----saved-secret-%03d\n", i, i)
	}
	req := httptest.NewRequest(http.MethodPut, initial.UploadURL, strings.NewReader(upload.String()))
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	req.Header.Set("X-Account-Filename", "batch-100.txt")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("upload=%d body=%s", w.Code, w.Body.String())
	}
	first := awaitRun(t, s, initial.ID)
	if first.Total != 100 || first.Completed != 100 || first.Succeeded != 100 {
		t.Fatalf("first=%+v", first)
	}

	listed := request(t, s.Handler(), http.MethodGet, "/api/account-files", "")
	var inventory struct {
		Files []savedAccountFile `json:"files"`
	}
	if listed.Code != http.StatusOK || json.Unmarshal(listed.Body.Bytes(), &inventory) != nil || len(inventory.Files) != 1 {
		t.Fatalf("list=%d body=%s", listed.Code, listed.Body.String())
	}
	saved := inventory.Files[0]
	if saved.Name != "batch-100.txt" || saved.Accounts != 100 || !validSavedAccountFileID(saved.ID) {
		t.Fatalf("saved=%+v", saved)
	}
	path := filepath.Join(root, savedAccountFilesDirectory, saved.ID+".txt")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("saved mode=%v", info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(raw), "saved-secret-100") {
		t.Fatalf("saved upload missing original rows: %v", err)
	}

	reusePayload, _ := json.Marshal(map[string]any{
		"mode": AccountVerificationMode, "proxy_api_url": provider.URL,
		"saved_account_file_id": saved.ID, "concurrency": 100,
		"timeout_seconds": 1, "max_attempts": 1,
	})
	reused := request(t, s.Handler(), http.MethodPost, "/api/verification-jobs", string(reusePayload))
	var secondInitial Snapshot
	if reused.Code != http.StatusAccepted || json.Unmarshal(reused.Body.Bytes(), &secondInitial) != nil || secondInitial.UploadURL != "" {
		t.Fatalf("reuse=%d body=%s", reused.Code, reused.Body.String())
	}
	second := awaitRun(t, s, secondInitial.ID)
	if second.Total != 100 || second.Completed != 100 || second.Succeeded != 100 || second.Concurrency != 100 {
		t.Fatalf("second=%+v", second)
	}
	t.Logf("SAVED_REUSE name=%s rows=%d mode=%o first=%d second=%d", saved.Name, saved.Accounts, info.Mode().Perm(), first.Succeeded, second.Succeeded)
}

func TestShutdownCancelsAnImportWaitingForItsBody(t *testing.T) {
	s := New(Config{DeviceRoot: filepath.Join(t.TempDir(), "devices"), VerificationMock: true})
	created := request(t, s.Handler(), http.MethodPost, "/api/verification-jobs", `{"mode":"account_verification","proxy_api_url":"https://proxy.example.test","concurrency":4}`)
	if created.Code != http.StatusCreated {
		t.Fatalf("create=%d body=%s", created.Code, created.Body.String())
	}
	var initial Snapshot
	if err := json.Unmarshal(created.Body.Bytes(), &initial); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	run := s.runs[initial.ID]
	run.mu.Lock()
	status := run.state.Status
	run.mu.Unlock()
	if status != "canceled" {
		t.Fatalf("status=%q", status)
	}
}
