package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"concurrentgo/internal/verifier"
)

func TestStandaloneDeviceBuildFillsTargetWithAutomaticWorkers(t *testing.T) {
	s := New(Config{DeviceRoot: t.TempDir(), VerificationMock: true})
	handler := s.Handler()
	body := []byte(`{"target":10,"register_workers":3,"timeout_seconds":5,"max_attempts":2,"proxy_ttl_seconds":60,"anisette_proxy":false}`)
	req := httptest.NewRequest(http.MethodPost, "/api/devices/build", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != http.StatusAccepted {
		t.Fatalf("start status=%d body=%s", response.Code, response.Body.String())
	}

	deadline := time.Now().Add(3 * time.Second)
	var snapshot deviceBuildSnapshot
	for time.Now().Before(deadline) {
		response = httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/devices", nil))
		if response.Code != http.StatusOK {
			t.Fatalf("inventory status=%d body=%s", response.Code, response.Body.String())
		}
		if err := json.Unmarshal(response.Body.Bytes(), &snapshot); err != nil {
			t.Fatal(err)
		}
		if snapshot.BuildStatus != "running" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if snapshot.BuildStatus != "completed" || snapshot.Target != 10 || snapshot.Workers != 10 || snapshot.Registered != 10 || snapshot.Available != 10 || snapshot.Idle != 10 || snapshot.Completed != 10 || snapshot.Failed != 0 {
		t.Fatalf("unexpected snapshot: %+v", snapshot)
	}
}

func TestStandaloneDeviceBuildOnlyFillsMissingDevices(t *testing.T) {
	root := t.TempDir()
	pool, err := verifier.NewPool(verifier.Config{Root: root, Origin: verifier.DefaultOrigin, Capacity: 4, Mock: true})
	if err != nil {
		t.Fatal(err)
	}
	for range 4 {
		lease, err := pool.Register(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		lease.Close()
	}
	pool.Close()

	s := New(Config{DeviceRoot: root, VerificationMock: true})
	body := []byte(`{"target":10,"register_workers":3,"timeout_seconds":5,"max_attempts":2,"proxy_ttl_seconds":60,"anisette_proxy":false}`)
	req := httptest.NewRequest(http.MethodPost, "/api/devices/build", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, req)
	if response.Code != http.StatusAccepted {
		t.Fatalf("start status=%d body=%s", response.Code, response.Body.String())
	}
	deadline := time.Now().Add(3 * time.Second)
	var snapshot deviceBuildSnapshot
	for time.Now().Before(deadline) {
		response = httptest.NewRecorder()
		s.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/devices", nil))
		if err := json.Unmarshal(response.Body.Bytes(), &snapshot); err != nil {
			t.Fatal(err)
		}
		if snapshot.BuildStatus != "running" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if snapshot.BuildStatus != "completed" || snapshot.Registered != 10 || snapshot.Completed != 10 || snapshot.Failed != 0 {
		t.Fatalf("snapshot=%+v", snapshot)
	}
	if inventory, err := verifier.Inspect(verifier.Config{Root: root, Origin: verifier.DefaultOrigin}); err != nil || inventory.Registered != 10 {
		t.Fatalf("inventory=%+v err=%v", inventory, err)
	}
}

func TestStandaloneDeviceBuildIgnoresLegacyWorkerSetting(t *testing.T) {
	s := New(Config{DeviceRoot: t.TempDir(), VerificationMock: true})
	body := []byte(`{"target":2,"register_workers":3}`)
	req := httptest.NewRequest(http.MethodPost, "/api/devices/build", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, req)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		response = httptest.NewRecorder()
		s.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/devices", nil))
		var snapshot deviceBuildSnapshot
		if err := json.Unmarshal(response.Body.Bytes(), &snapshot); err != nil {
			t.Fatal(err)
		}
		if snapshot.BuildStatus != "running" {
			if snapshot.BuildStatus != "completed" || snapshot.Workers != 2 || snapshot.Registered != 2 {
				t.Fatalf("snapshot=%+v", snapshot)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("device build did not finish")
}
