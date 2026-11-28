package verifier

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func persistMockDevices(t *testing.T, cfg Config, amount int) {
	t.Helper()
	cfg.Capacity = amount
	cfg.Mock = true
	pool, err := NewPool(cfg)
	if err != nil {
		t.Fatal(err)
	}
	leases := make([]*Lease, 0, amount)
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

func TestClearPersistentDevicesOnlyClearsSelectedOrigin(t *testing.T) {
	root := t.TempDir()
	defaultConfig := Config{Root: root, Origin: DefaultOrigin}
	otherConfig := Config{Root: root, Origin: "http://localhost:18080"}
	persistMockDevices(t, defaultConfig, 2)
	persistMockDevices(t, otherConfig, 1)
	_, _, defaultBase, err := deviceStorage(defaultConfig)
	if err != nil {
		t.Fatal(err)
	}
	baseFile := filepath.Join(defaultBase, "keep.txt")
	baseDirectoryFile := filepath.Join(defaultBase, "other", "keep.txt")
	if err := os.MkdirAll(filepath.Dir(baseDirectoryFile), 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{baseFile, baseDirectoryFile} {
		if err := os.WriteFile(path, []byte("keep-base"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	resultPath := filepath.Join(root, "results", "keep.jsonl")
	if err := os.MkdirAll(filepath.Dir(resultPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(resultPath, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}

	before, err := ClearPersistentDevices(defaultConfig)
	if err != nil {
		t.Fatal(err)
	}
	if before.Registered != 2 {
		t.Fatalf("cleared=%d", before.Registered)
	}
	if snapshot, err := Inspect(defaultConfig); err != nil || snapshot.Registered != 0 {
		t.Fatalf("default snapshot=%+v err=%v", snapshot, err)
	}
	if snapshot, err := Inspect(otherConfig); err != nil || snapshot.Registered != 1 {
		t.Fatalf("other origin snapshot=%+v err=%v", snapshot, err)
	}
	if data, err := os.ReadFile(resultPath); err != nil || string(data) != "keep" {
		t.Fatalf("result sentinel data=%q err=%v", data, err)
	}
	for _, path := range []string{baseFile, baseDirectoryFile} {
		if data, err := os.ReadFile(path); err != nil || string(data) != "keep-base" {
			t.Fatalf("base sentinel %s data=%q err=%v", path, data, err)
		}
	}
	if again, err := ClearPersistentDevices(defaultConfig); err != nil || again.Registered != 0 {
		t.Fatalf("idempotent clear=%+v err=%v", again, err)
	}
}

func TestClearPersistentDevicesRejectsSymlinkBoundary(t *testing.T) {
	root := t.TempDir()
	cfg, _, base, err := deviceStorage(Config{Root: root, Origin: DefaultOrigin})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(base), 0700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	sentinel := filepath.Join(outside, "keep.txt")
	if err := os.WriteFile(sentinel, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, base); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := ClearPersistentDevices(cfg); err == nil {
		t.Fatal("expected symlink boundary rejection")
	}
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "outside" {
		t.Fatalf("outside sentinel data=%q err=%v", data, err)
	}
}
