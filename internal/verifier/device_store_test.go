package verifier

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestSQLiteStoreMigratesLegacyJSONOnce(t *testing.T) {
	root := t.TempDir()
	cfg, key, base, err := deviceStorage(Config{Root: root, Origin: DefaultOrigin})
	if err != nil {
		t.Fatal(err)
	}
	identifier := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
	adi := base64.StdEncoding.EncodeToString([]byte("legacy-adi"))
	envelope := stateEnvelope{Schema: 2, Origin: cfg.Origin, Uses: 7, State: deviceState{Identifier: identifier, ADIPB: &adi}}
	data, _ := json.Marshal(envelope)
	directory := filepath.Join(base, "01")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, key+".json"), data, 0600); err != nil {
		t.Fatal(err)
	}

	snapshot, err := Inspect(Config{Root: root, Origin: DefaultOrigin})
	if err != nil || snapshot.Registered != 1 || snapshot.Idle != 1 {
		t.Fatalf("snapshot=%+v err=%v", snapshot, err)
	}
	if info, err := os.Stat(filepath.Join(root, deviceDatabaseName)); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("database info=%v err=%v", info, err)
	}
	// A second open reads the database marker and must not duplicate the row.
	if snapshot, err = Inspect(Config{Root: root, Origin: DefaultOrigin}); err != nil || snapshot.Registered != 1 {
		t.Fatalf("second snapshot=%+v err=%v", snapshot, err)
	}
}

func TestSQLitePoolDoesNotPreallocateHugeCapacityOrWritePerDeviceJSON(t *testing.T) {
	root := t.TempDir()
	pool, err := NewPool(Config{Root: root, Origin: DefaultOrigin, Capacity: 10_000_000, Mock: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	lease, err := pool.Register(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	lease.Close()
	if snapshot := pool.Snapshot(); snapshot.Registered != 1 || snapshot.Idle != 1 {
		t.Fatalf("snapshot=%+v", snapshot)
	}
	_, _, legacy, _ := deviceStorage(Config{Root: root, Origin: DefaultOrigin})
	files, err := filepath.Glob(filepath.Join(legacy, "*", "*.json"))
	if err != nil || len(files) != 0 {
		t.Fatalf("per-device files=%v err=%v", files, err)
	}
}

func TestSQLitePoolConcurrentClaimsAreUnique(t *testing.T) {
	const amount = 32
	pool, err := NewPool(Config{Root: t.TempDir(), Origin: DefaultOrigin, Capacity: amount, Mock: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var wg sync.WaitGroup
	results := make(chan *Lease, amount)
	errors := make(chan error, amount)
	for range amount {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lease, err := pool.Acquire(context.Background(), nil)
			if err != nil {
				errors <- err
				return
			}
			results <- lease
		}()
	}
	wg.Wait()
	close(results)
	close(errors)
	for err := range errors {
		t.Fatal(err)
	}
	seen := map[int]bool{}
	for lease := range results {
		if seen[lease.Slot()] {
			t.Fatalf("duplicate slot %d", lease.Slot())
		}
		seen[lease.Slot()] = true
		lease.Close()
	}
	if len(seen) != amount {
		t.Fatalf("claimed=%d", len(seen))
	}
}
