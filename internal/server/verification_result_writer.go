package server

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// A bounded single-writer queue keeps disk latency out of worker critical
// sections. verifierRow deliberately contains no password.
type verificationResultWriter struct {
	path string
	ch   chan verifierRow
	done chan struct{}
	mu   sync.Mutex
	err  error
}

func newVerificationResultWriter(root, runID string, queue int) (*verificationResultWriter, error) {
	dir := filepath.Join(root, "results")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, runID+".jsonl")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return nil, err
	}
	if queue < 1 {
		queue = 1
	}
	w := &verificationResultWriter{path: path, ch: make(chan verifierRow, queue), done: make(chan struct{})}
	go func() {
		defer close(w.done)
		defer f.Close()
		buf := bufio.NewWriterSize(f, 64<<10)
		enc := json.NewEncoder(buf)
		for row := range w.ch {
			record := map[string]any{"at": time.Now().UTC(), "email": row.Email, "status": row.Status, "kind": row.Kind, "stage": row.Stage, "proxy": row.Proxy, "device_id": row.DeviceID, "device_uses": row.DeviceUses, "device_limit": row.DeviceLimit, "http": row.HTTP, "apple_ec": row.EC, "attempts": row.Attempts, "ms": row.MS, "total_ms": row.TotalMS, "attempt_history": row.AttemptHistory, "detail": row.Detail}
			if err := enc.Encode(record); err != nil {
				w.setError(err)
				break
			}
		}
		if err := buf.Flush(); err != nil {
			w.setError(err)
		}
		if err := f.Sync(); err != nil {
			w.setError(err)
		}
	}()
	return w, nil
}

func (w *verificationResultWriter) setError(err error) {
	w.mu.Lock()
	if w.err == nil {
		w.err = err
	}
	w.mu.Unlock()
}

// Write persists one already-finalized account row. Cancellation must not race
// the send: once the API state contains a terminal row, JSONL must contain the
// same row unless the writer itself has failed.
func (w *verificationResultWriter) Write(row verifierRow) bool {
	select {
	case w.ch <- row:
		return true
	case <-w.done:
		return false
	}
}
func (w *verificationResultWriter) Close() error {
	close(w.ch)
	<-w.done
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}
