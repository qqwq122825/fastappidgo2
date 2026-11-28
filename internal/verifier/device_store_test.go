package verifier

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSQLiteStoreMigratesLegacyJSONOnce(t *testing.T) {
	root := t.TempDir()
	cfg, key, base, err := deviceStorage(Config{Root: root, Origin: DefaultOrigin})
	if err != nil {
		t.Fatal(err)
	}
	identifier := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
	adi := base64.StdEncoding.EncodeToString([]byte("legacy-adi"))
	profile := localDeviceProfile([]byte("0123456789abcdef"))
	envelope := stateEnvelope{Schema: 3, Origin: cfg.Origin, Uses: 7, State: deviceState{Identifier: identifier, ADIPB: &adi, Profile: profile}}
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

func TestLocalDeviceProfileIsPersistedAndReused(t *testing.T) {
	root := t.TempDir()
	cfg := Config{Root: root, Origin: DefaultOrigin, Capacity: 2, Mock: true}
	pool, err := NewPool(cfg)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := pool.Register(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if lease.dev.identity == nil || lease.dev.headerExpiry.IsZero() || lease.dev.headerUses != 0 {
		t.Fatalf("device became ready before complete public headers: %+v", lease.dev)
	}
	first, err := lease.Identity(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !lease.dev.state.Profile.valid() {
		t.Fatalf("invalid profile: %+v", lease.dev.state.Profile)
	}
	wantInfo, wantUA := first["X-Mme-Client-Info"], first["User-Agent"]
	lease.Close()
	if err := pool.Close(); err != nil {
		t.Fatal(err)
	}

	pool, err = NewPool(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	lease, err = pool.Acquire(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	second, err := lease.Identity(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if second["X-Mme-Client-Info"] != wantInfo || second["User-Agent"] != wantUA {
		t.Fatalf("profile changed: first=%q/%q second=%q/%q", wantInfo, wantUA, second["X-Mme-Client-Info"], second["User-Agent"])
	}
}

func TestDeviceDefaultsMatchRegistrationFlow(t *testing.T) {
	cfg := normalizedConfig(Config{})
	if cfg.Timeout != 20*time.Second || cfg.HeaderMaxUses != 15 {
		t.Fatalf("defaults timeout=%s header_uses=%d", cfg.Timeout, cfg.HeaderMaxUses)
	}
}

func TestLocalDeviceProfilesUseCompatibleVersionAndDifferentModels(t *testing.T) {
	first := localDeviceProfile(append([]byte{0}, make([]byte, 15)...))
	second := localDeviceProfile(append([]byte{1}, make([]byte, 15)...))
	if !first.valid() || !second.valid() {
		t.Fatalf("invalid profiles: %+v %+v", first, second)
	}
	if first.Model == second.Model {
		t.Fatalf("models should differ: %s", first.Model)
	}
	for _, profile := range []deviceProfile{first, second} {
		if !strings.Contains(profile.ClientInfo, "Mac OS X;10.13.6;17G65") || profile.UserAgent != localDeviceUserAgent {
			t.Fatalf("incompatible profile: %+v", profile)
		}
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
