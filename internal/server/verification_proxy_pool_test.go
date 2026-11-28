package server

import (
	"context"
	"fmt"
	"testing"
	"time"

	"concurrentgo/internal/proxyfetch"
)

func poolWithIdle(n int) *verificationProxyPool {
	p := &verificationProxyPool{ctx: context.Background(), ttl: time.Minute, idleTarget: 1000, lowWater: 500, maxTotal: 2000, maxLeases: 4, notify: make(chan struct{}), refill: make(chan struct{}, 1)}
	for i := 0; i < n; i++ {
		p.records = append(p.records, &verificationProxyRecord{ep: proxyfetch.Endpoint{Host: fmt.Sprintf("10.0.%d.%d", i/250, i%250+1), Port: 1000 + i}, expires: time.Now().Add(time.Minute)})
	}
	return p
}

func TestRefillThresholdIsStrictlyBelowHalf(t *testing.T) {
	p := poolWithIdle(500)
	p.mu.Lock()
	p.requestRefillLocked(time.Now())
	p.mu.Unlock()
	select {
	case <-p.refill:
		t.Fatal("500 idle must not trigger refill")
	default:
	}
	p.records = p.records[:499]
	p.mu.Lock()
	p.requestRefillLocked(time.Now())
	p.mu.Unlock()
	select {
	case <-p.refill:
	default:
		t.Fatal("499 idle must trigger refill")
	}
}

func TestAcquirePrefersIdleBeforeShared(t *testing.T) {
	p := poolWithIdle(2)
	p.records[0].leases = 1
	l, err := p.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if l.record != p.records[1] {
		t.Fatal("did not prefer idle endpoint")
	}
	l.Close()
}

func TestExpiredIdleProxyIsRemoved(t *testing.T) {
	p := poolWithIdle(1)
	p.records[0].expires = time.Now().Add(-time.Second)
	p.mu.Lock()
	p.pruneLocked(time.Now())
	p.mu.Unlock()
	if got := p.Snapshot(); got.Total != 0 || got.Expired != 1 {
		t.Fatalf("snapshot=%+v", got)
	}
}

func TestVerificationProxySnapshotCountsDuplicateEndpoints(t *testing.T) {
	p := poolWithIdle(0)
	expires := time.Now().Add(time.Minute)
	p.records = []*verificationProxyRecord{
		{ep: proxyfetch.Endpoint{Host: "127.0.0.1", Port: 1080}, expires: expires},
		{ep: proxyfetch.Endpoint{Host: "127.0.0.1", Port: 1080}, expires: expires},
		{ep: proxyfetch.Endpoint{Host: "127.0.0.2", Port: 1080}, expires: expires},
	}
	snapshot := p.Snapshot()
	if snapshot.Total != 3 || snapshot.Unique != 2 {
		t.Fatalf("snapshot=%+v", snapshot)
	}
}
