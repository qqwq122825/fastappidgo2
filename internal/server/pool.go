package server

import (
	"context"
	"sync/atomic"
	"time"

	"concurrentgo/internal/proxyfetch"
)

// A run takes at most two batches. Entries and corresponding expiry times are
// immutable once workers start. Workers reuse live entries via an atomic
// round-robin index: no provider calls, mutex or unbounded queues in the hot path.
// Missing/zero expiry times intentionally retain the older unlimited fixture
// behavior. Real provider leases are assigned by the run's prefetch stage.
type proxyPool struct {
	entries   []proxyfetch.Endpoint
	expiresAt []time.Time
	next      atomic.Uint64
}

func (p *proxyPool) get(ctx context.Context) (proxyfetch.Endpoint, error) {
	ep, _, err := p.getLease(ctx)
	return ep, err
}

func (p *proxyPool) getLease(ctx context.Context) (proxyfetch.Endpoint, time.Time, error) {
	if err := ctx.Err(); err != nil {
		return proxyfetch.Endpoint{}, time.Time{}, err
	}
	count := uint64(len(p.entries))
	if count == 0 {
		return proxyfetch.Endpoint{}, time.Time{}, &proxyfetch.Error{Code: "proxy_parse", Message: "代理池为空"}
	}
	// Reserve one start index, then scan locally. Incrementing the shared index
	// on each skipped entry can cause concurrent callers to repeatedly inspect
	// only expired slots and falsely report that every lease has expired.
	reservation := p.next.Add(1)
	start := (reservation - 1) % count
	for offset := uint64(0); offset < count; offset++ {
		if err := ctx.Err(); err != nil {
			return proxyfetch.Endpoint{}, time.Time{}, err
		}
		index := (start + offset) % count
		var expiry time.Time
		if index < uint64(len(p.expiresAt)) {
			expiry = p.expiresAt[index]
		}
		if expiry.IsZero() || time.Now().Before(expiry) {
			// If nobody reserved a newer start, skip the expired prefix in
			// the shared cursor as well. This preserves fair rotation among
			// remaining live entries without overwriting concurrent callers.
			if offset > 0 {
				p.next.CompareAndSwap(reservation, reservation+offset)
			}
			return p.entries[index], expiry, nil
		}
	}
	return proxyfetch.Endpoint{}, time.Time{}, &proxyfetch.Error{Code: "proxy_expired", Message: "代理池已到安全过期时间，请重新领取后测试"}
}
