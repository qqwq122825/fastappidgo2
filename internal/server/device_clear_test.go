package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"concurrentgo/internal/verifier"
)

func createPersistedDeviceFixtures(t *testing.T, root string, amount int) {
	t.Helper()
	pool, err := verifier.NewPool(verifier.Config{Root: root, Origin: verifier.DefaultOrigin, Capacity: amount, Mock: true})
	if err != nil {
		t.Fatal(err)
	}
	leases := make([]*verifier.Lease, 0, amount)
	for range amount {
		lease, err := pool.Acquire(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		leases = append(leases, lease)
	}
	for _, lease := range leases {
		lease.Close()
	}
}

func TestClearDevicesAPIIsIdempotentAndPreservesResults(t *testing.T) {
	root := t.TempDir()
	createPersistedDeviceFixtures(t, root, 2)
	deviceBases, err := filepath.Glob(filepath.Join(root, "*", "devices"))
	if err != nil || len(deviceBases) != 1 {
		t.Fatalf("device bases=%v err=%v", deviceBases, err)
	}
	settings := filepath.Join(deviceBases[0], "proxy-source.json")
	resultPath := filepath.Join(root, "results", "keep.jsonl")
	if err := os.MkdirAll(filepath.Dir(resultPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(resultPath, []byte("keep-result"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settings, []byte("{\"proxy_api_url\":\"https://proxy.example.test\"}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s := New(Config{DeviceRoot: root, ProxySettingsPath: settings, VerificationMock: true})
	h := s.Handler()

	w := request(t, h, http.MethodDelete, "/api/devices", "")
	if w.Code != http.StatusOK {
		t.Fatalf("clear status=%d body=%s", w.Code, w.Body.String())
	}
	var response struct {
		Cleared, Available, Idle, Registered, InUse, Registering int
		Source                                                   string
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Cleared != 2 || response.Available != 0 || response.Idle != 0 || response.Registered != 0 || response.InUse != 0 || response.Registering != 0 || response.Source != "persistent_store" {
		t.Fatalf("response=%+v", response)
	}
	if inventory := request(t, h, http.MethodGet, "/api/devices", ""); inventory.Code != http.StatusOK || !strings.Contains(inventory.Body.String(), `"registered":0`) {
		t.Fatalf("inventory status=%d body=%s", inventory.Code, inventory.Body.String())
	}
	for path, want := range map[string]string{resultPath: "keep-result", settings: "{\"proxy_api_url\":\"https://proxy.example.test\"}\n"} {
		if data, err := os.ReadFile(path); err != nil || string(data) != want {
			t.Fatalf("preserved %s data=%q err=%v", path, data, err)
		}
	}
	if second := request(t, h, http.MethodDelete, "/api/devices", ""); second.Code != http.StatusOK || !strings.Contains(second.Body.String(), `"cleared":0`) {
		t.Fatalf("second status=%d body=%s", second.Code, second.Body.String())
	}
}

func TestClearDevicesAPIRejectsActiveRun(t *testing.T) {
	root := t.TempDir()
	createPersistedDeviceFixtures(t, root, 1)
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	run := &Run{state: Snapshot{ID: "active", Status: "running", Mode: AccountVerificationMode}, cancel: cancel, done: make(chan struct{})}
	s := New(Config{DeviceRoot: root, VerificationMock: true})
	s.runs[run.state.ID] = run
	s.order = append(s.order, run.state.ID)

	w := request(t, s.Handler(), http.MethodDelete, "/api/devices", "")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "已有任务运行中") {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if inventory, err := verifier.Inspect(verifier.Config{Root: root, Origin: verifier.DefaultOrigin}); err != nil || inventory.Registered != 1 {
		t.Fatalf("inventory=%+v err=%v", inventory, err)
	}
	close(run.done)
	if cleared := request(t, s.Handler(), http.MethodDelete, "/api/devices", ""); cleared.Code != http.StatusOK {
		t.Fatalf("after completion status=%d body=%s", cleared.Code, cleared.Body.String())
	}
}

func TestClearDevicesAPIHidesStorageErrorDetails(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "not-a-directory")
	if err := os.WriteFile(root, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	s := New(Config{DeviceRoot: root})
	w := request(t, s.Handler(), http.MethodDelete, "/api/devices", "")
	if w.Code != http.StatusInternalServerError || w.Body.String() != "{\"error\":\"无法清空设备库存\"}\n" || strings.Contains(w.Body.String(), root) {
		t.Fatalf("status=%d body=%q", w.Code, w.Body.String())
	}
}
