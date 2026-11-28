package server

import (
	"context"
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"concurrentgo/internal/proxyfetch"
)

func poolEndpoint(port int) proxyfetch.Endpoint {
	return proxyfetch.Endpoint{Host: "127.0.0.1", Port: port}
}

func TestPoolRotatingReuseWithoutExpiry(t *testing.T) {
	pool := &proxyPool{entries: []proxyfetch.Endpoint{poolEndpoint(1001), poolEndpoint(1002), poolEndpoint(1003)}}
	for i := 0; i < 12; i++ {
		ep, expiry, err := pool.getLease(context.Background())
		if err != nil || !expiry.IsZero() || ep.Port != 1001+i%3 {
			t.Fatalf("rotation %d: port=%d expiry=%v err=%v", i, ep.Port, expiry, err)
		}
	}
	ep, err := pool.get(context.Background())
	if err != nil || ep.Port != 1001 {
		t.Fatalf("compatibility wrapper: %v %v", ep, err)
	}
}

func TestPoolSkipsExpiredEntries(t *testing.T) {
	now := time.Now()
	live := now.Add(time.Hour)
	pool := &proxyPool{
		entries:   []proxyfetch.Endpoint{poolEndpoint(1001), poolEndpoint(1002), poolEndpoint(1003)},
		expiresAt: []time.Time{now.Add(-time.Second), live, now.Add(-time.Minute)},
	}
	for i := 0; i < 9; i++ {
		ep, expiry, err := pool.getLease(context.Background())
		if err != nil || ep.Port != 1002 || !expiry.Equal(live) {
			t.Fatalf("expired entry selected: %+v %v %v", ep, expiry, err)
		}
	}
}

func TestPoolAllExpired(t *testing.T) {
	past := time.Now().Add(-time.Second)
	pool := &proxyPool{entries: []proxyfetch.Endpoint{poolEndpoint(1001), poolEndpoint(1002)}, expiresAt: []time.Time{past, past}}
	ep, expiry, err := pool.getLease(context.Background())
	var typed *proxyfetch.Error
	if !errors.As(err, &typed) || typed.Code != "proxy_expired" || typed.Message != "代理池已到安全过期时间，请重新领取后测试" {
		t.Fatalf("wrong expiry error: %v", err)
	}
	if ep.Host != "" || !expiry.IsZero() {
		t.Fatal("expired lease must not be returned")
	}
	// One bounded rotation start was reserved, not an unbounded shared scan.
	if pool.next.Load() != 1 {
		t.Fatal("unexpected round-robin increments")
	}
}

func TestPoolCanceledAndEmpty(t *testing.T) {
	pool := &proxyPool{entries: []proxyfetch.Endpoint{poolEndpoint(1001)}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := pool.getLease(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled pool: %v", err)
	}
	if pool.next.Load() != 0 {
		t.Fatal("canceled request consumed rotation index")
	}
	if _, err := pool.get(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled wrapper: %v", err)
	}
	if _, _, err := (&proxyPool{}).getLease(context.Background()); proxyfetch.ErrorCode(err) != "proxy_parse" {
		t.Fatalf("empty pool: %v", err)
	}
}

func TestPoolMultipleBatchLeases(t *testing.T) {
	now := time.Now()
	firstBatch := now.Add(-time.Second)
	secondBatch := now.Add(time.Hour)
	// Simulate independently timestamped batches: first batch aged out while
	// endpoints from the later batch remain eligible and retain their lease.
	pool := &proxyPool{
		entries:   []proxyfetch.Endpoint{poolEndpoint(1001), poolEndpoint(1002), poolEndpoint(2001), poolEndpoint(2002)},
		expiresAt: []time.Time{firstBatch, firstBatch, secondBatch, secondBatch},
	}
	seen := map[int]bool{}
	for i := 0; i < 8; i++ {
		ep, expiry, err := pool.getLease(context.Background())
		if err != nil || ep.Port < 2001 || !expiry.Equal(secondBatch) {
			t.Fatalf("wrong batch lease: %+v %v %v", ep, expiry, err)
		}
		seen[ep.Port] = true
	}
	if len(seen) != 2 {
		t.Fatal("later batch was not reused")
	}
}

func TestPoolZeroAndMissingExpiryCompatibility(t *testing.T) {
	pool := &proxyPool{
		entries:   []proxyfetch.Endpoint{poolEndpoint(1001), poolEndpoint(1002), poolEndpoint(1003)},
		expiresAt: []time.Time{time.Now().Add(-time.Second), {}},
	}
	for i := 0; i < 6; i++ {
		ep, expiry, err := pool.getLease(context.Background())
		if err != nil || ep.Port == 1001 || !expiry.IsZero() {
			t.Fatalf("unlimited fixture compatibility: %+v %v %v", ep, expiry, err)
		}
	}
}

func TestPoolConcurrentExpiredScanAndIndexOverflow(t *testing.T) {
	now := time.Now()
	live := now.Add(time.Hour)
	pool := &proxyPool{
		entries:   []proxyfetch.Endpoint{poolEndpoint(1001), poolEndpoint(1002)},
		expiresAt: []time.Time{now.Add(-time.Second), live},
	}
	pool.next.Store(math.MaxUint64 - 20)
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < 100; n++ {
				ep, expiry, err := pool.getLease(context.Background())
				if err != nil || ep.Port != 1002 || !expiry.Equal(live) {
					t.Errorf("false expired result under concurrency: %+v %v %v", ep, expiry, err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestPoolRotatesAcrossLiveEntriesAfterExpiredPrefix(t *testing.T) {
	now := time.Now()
	pool := &proxyPool{
		entries:   []proxyfetch.Endpoint{poolEndpoint(1001), poolEndpoint(1002), poolEndpoint(1003)},
		expiresAt: []time.Time{now.Add(-time.Second), now.Add(time.Hour), now.Add(time.Hour)},
	}
	for i := 0; i < 10; i++ {
		ep, _, err := pool.getLease(context.Background())
		want := 1002 + i%2
		if err != nil || ep.Port != want {
			t.Fatalf("unfair live rotation at %d: got %d want %d err=%v", i, ep.Port, want, err)
		}
	}
}
