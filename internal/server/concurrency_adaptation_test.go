package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAccountVerificationClampsConcurrencyToAccountCount(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "offline fixture", http.StatusBadGateway)
	}))
	defer provider.Close()

	accounts := make([]string, 555)
	for i := range accounts {
		accounts[i] = fmt.Sprintf("fixture-%03d@example.test----secret", i)
	}
	payload, err := json.Marshal(map[string]any{
		"mode":            AccountVerificationMode,
		"proxy_api_url":   provider.URL,
		"accounts":        accounts,
		"concurrency":     1000,
		"timeout_seconds": 1,
		"max_attempts":    1,
	})
	if err != nil {
		t.Fatal(err)
	}

	s := New(Config{DeviceRoot: t.TempDir() + "/devices", VerificationMock: true})
	w := request(t, s.Handler(), http.MethodPost, "/api/runs", string(payload))
	if w.Code != http.StatusAccepted {
		t.Fatalf("create status=%d body=%s", w.Code, w.Body.String())
	}
	var initial Snapshot
	if err := json.Unmarshal(w.Body.Bytes(), &initial); err != nil {
		t.Fatal(err)
	}
	if initial.Total != 555 || initial.Concurrency != 555 {
		t.Fatalf("initial total=%d concurrency=%d", initial.Total, initial.Concurrency)
	}
	final := awaitRun(t, s, initial.ID)
	if final.Total != 555 || final.Concurrency != 555 || final.Completed != 555 || final.Failed != 555 {
		t.Fatalf("final total=%d concurrency=%d completed=%d failed=%d", final.Total, final.Concurrency, final.Completed, final.Failed)
	}
}

func TestAccountVerificationRejectsRequestedConcurrencyAboveLimit(t *testing.T) {
	s := New(Config{DeviceRoot: t.TempDir() + "/devices", VerificationMock: true})
	payload := fmt.Sprintf(`{"mode":"account_verification","proxy_api_url":"https://proxy.example.test","accounts":["fixture@example.test----secret"],"concurrency":%d}`, MaxConcurrency+1)
	w := request(t, s.Handler(), http.MethodPost, "/api/runs", payload)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "concurrency 1..4000") {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
}
