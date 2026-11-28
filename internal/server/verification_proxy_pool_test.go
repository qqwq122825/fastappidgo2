package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"concurrentgo/internal/proxyfetch"
)

func poolWithIdle(n int) *verificationProxyPool {
	p := &verificationProxyPool{ctx: context.Background(), ttl: time.Minute, idleTarget: 1000, lowWater: 500, maxTotal: 2000, maxLeases: 4, quarantine: make(map[string]time.Time), notify: make(chan struct{}), refill: make(chan struct{}, 1)}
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

func TestVerificationProxyFetchDeduplicatesProviderRows(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "127.0.0.1:1080\n127.0.0.1:1080\n127.0.0.2:1080\n127.0.0.1:1080\n")
	}))
	defer provider.Close()
	p := poolWithIdle(0)
	p.api = provider.URL
	added, err := p.fetch(4)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := p.Snapshot()
	if added != 2 || snapshot.Total != 2 || snapshot.Unique != 2 || snapshot.Duplicates != 2 {
		t.Fatalf("added=%d snapshot=%+v", added, snapshot)
	}
}

func TestRejectedLeaseCannotBeReacquired(t *testing.T) {
	p := poolWithIdle(2)
	first, err := p.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	failedAddress := first.Endpoint().SafeAddress()
	first.Reject()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	next, err := p.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if next.Endpoint().SafeAddress() == failedAddress {
		t.Fatalf("reacquired rejected endpoint %s", failedAddress)
	}
	snapshot := p.Snapshot()
	if snapshot.Rejected != 1 || snapshot.Total != 1 || snapshot.Unique != 1 {
		t.Fatalf("snapshot=%+v", snapshot)
	}
}

func TestRejectExpiresEveryDuplicateRecordAndBlocksRefetch(t *testing.T) {
	p := poolWithIdle(0)
	expires := time.Now().Add(time.Minute)
	failed := proxyfetch.Endpoint{Host: "127.0.0.1", Port: 1080}
	good := proxyfetch.Endpoint{Host: "127.0.0.2", Port: 1080}
	p.records = []*verificationProxyRecord{
		{ep: failed, expires: expires},
		{ep: failed, expires: expires},
		{ep: good, expires: expires},
	}
	lease, err := p.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	lease.Reject()
	if snapshot := p.Snapshot(); snapshot.Total != 1 || snapshot.Unique != 1 || snapshot.Rejected != 1 {
		t.Fatalf("after reject snapshot=%+v", snapshot)
	}

	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "127.0.0.1:1080\n127.0.0.3:1080\n")
	}))
	defer provider.Close()
	p.api = provider.URL
	added, err := p.fetch(2)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := p.Snapshot()
	if added != 1 || snapshot.Total != 2 || snapshot.Unique != 2 || snapshot.Duplicates != 1 {
		t.Fatalf("added=%d snapshot=%+v", added, snapshot)
	}
}

func TestHundredConcurrentFailuresReacquireDifferentEndpoints(t *testing.T) {
	provider := verificationRotatingFailureProvider(t)
	defer provider.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p, err := newVerificationProxyPool(ctx, provider.URL+"?num=1000", 100, 100, 200, time.Minute, nil)
	if err != nil {
		t.Fatal(err)
	}

	var acquired sync.WaitGroup
	var workers sync.WaitGroup
	acquired.Add(100)
	workers.Add(100)
	release := make(chan struct{})
	results := make(chan bool, 100)
	for i := 0; i < 100; i++ {
		go func() {
			defer workers.Done()
			first, err := p.Acquire(ctx)
			if err != nil {
				results <- false
				acquired.Done()
				return
			}
			before := first.Endpoint().SafeAddress()
			acquired.Done()
			<-release
			first.Reject()
			next, err := p.Acquire(ctx)
			if err != nil {
				results <- false
				return
			}
			results <- next.Endpoint().SafeAddress() != before
			next.Close()
		}()
	}
	acquired.Wait()
	close(release)
	workers.Wait()
	close(results)
	changed := 0
	for ok := range results {
		if ok {
			changed++
		}
	}
	snapshot := p.Snapshot()
	if changed != 100 || snapshot.Rejected != 100 {
		t.Fatalf("changed=%d snapshot=%+v", changed, snapshot)
	}
	t.Logf("PROXY_FAILOVER_100 changed=%d rejected=%d unique=%d idle=%d", changed, snapshot.Rejected, snapshot.Unique, snapshot.Idle)
}
