package server

import (
	"context"
	"sync"
	"time"

	"concurrentgo/internal/proxyfetch"
)

// verificationProxyPool implements the document's bounded, event-driven IP
// pool: idle endpoints are preferred, active endpoints may be shared up to a
// fixed lease count, TTL never renews, and only one refiller calls the provider.
type verificationProxyPool struct {
	ctx                                       context.Context
	api                                       string
	ttl                                       time.Duration
	idleTarget, lowWater, maxTotal, maxLeases int
	onFetch                                   func(int)

	mu               sync.Mutex
	records          []*verificationProxyRecord
	quarantine       map[string]time.Time
	fetching         int
	fetches, expired int
	duplicates       int
	rejected         int
	notify           chan struct{}
	refill           chan struct{}
}

type verificationProxyRecord struct {
	ep      proxyfetch.Endpoint
	expires time.Time
	leases  int
}

type verificationProxyLease struct {
	pool   *verificationProxyPool
	record *verificationProxyRecord
	once   sync.Once
}

type verificationProxySnapshot struct{ Total, Unique, Idle, InUse, Leases, Fetching, Fetches, Expired, Duplicates, Rejected int }

func newVerificationProxyPool(ctx context.Context, api string, initial, idleTarget, maxTotal int, ttl time.Duration, onFetch func(int)) (*verificationProxyPool, error) {
	if initial < 1 {
		initial = 1
	}
	if idleTarget < 1 {
		idleTarget = 1
	}
	if maxTotal < idleTarget {
		maxTotal = idleTarget
	}
	p := &verificationProxyPool{ctx: ctx, api: api, ttl: ttl, idleTarget: idleTarget, lowWater: idleTarget / 2, maxTotal: maxTotal, maxLeases: 4, onFetch: onFetch, quarantine: make(map[string]time.Time), notify: make(chan struct{}), refill: make(chan struct{}, 1)}
	if p.lowWater < 1 {
		p.lowWater = 1
	}
	if _, err := p.fetch(initial); err != nil {
		return nil, err
	}
	go p.refillLoop()
	return p, nil
}

func (p *verificationProxyPool) signalLocked() { close(p.notify); p.notify = make(chan struct{}) }

func (p *verificationProxyPool) pruneLocked(now time.Time) {
	kept := p.records[:0]
	for _, r := range p.records {
		if !now.Before(r.expires) && r.leases == 0 {
			p.expired++
			continue
		}
		kept = append(kept, r)
	}
	p.records = kept
	for key, until := range p.quarantine {
		if !now.Before(until) {
			delete(p.quarantine, key)
		}
	}
}

func (p *verificationProxyPool) idleLocked(now time.Time) int {
	n := 0
	for _, r := range p.records {
		if now.Before(r.expires) && r.leases == 0 {
			n++
		}
	}
	return n
}

func (p *verificationProxyPool) requestRefillLocked(now time.Time) {
	if p.idleLocked(now) >= p.lowWater {
		return
	} // 500 is stable; 499 triggers.
	select {
	case p.refill <- struct{}{}:
	default:
	}
}

func (p *verificationProxyPool) fetch(amount int) (int, error) {
	if amount < 1 {
		return 0, nil
	}
	if amount > 1000 {
		amount = 1000
	}
	p.mu.Lock()
	p.fetching += amount
	p.signalLocked()
	p.mu.Unlock()
	if p.onFetch != nil {
		p.onFetch(1)
	}
	issued := time.Now()
	endpoints, err := proxyfetch.FetchBatch(p.ctx, p.api, amount)
	p.mu.Lock()
	p.fetching -= amount
	added := 0
	if err == nil {
		p.fetches++
		p.pruneLocked(time.Now())
		existing := make(map[string]struct{}, len(p.records)+len(endpoints))
		for _, record := range p.records {
			existing[record.ep.SafeAddress()] = struct{}{}
		}
		for _, ep := range endpoints {
			if len(p.records) >= p.maxTotal {
				break
			}
			key := ep.SafeAddress()
			if until, blocked := p.quarantine[key]; blocked && time.Now().Before(until) {
				p.duplicates++
				continue
			}
			if _, duplicate := existing[key]; duplicate {
				p.duplicates++
				continue
			}
			p.records = append(p.records, &verificationProxyRecord{ep: ep, expires: issued.Add(p.ttl)})
			existing[key] = struct{}{}
			added++
		}
	}
	p.signalLocked()
	p.mu.Unlock()
	return added, err
}

func (p *verificationProxyPool) refillLoop() {
	backoff := 200 * time.Millisecond
	for {
		select {
		case <-p.ctx.Done():
			return
		case <-p.refill:
		}
		for {
			p.mu.Lock()
			now := time.Now()
			p.pruneLocked(now)
			gap := p.idleTarget - p.idleLocked(now)
			room := p.maxTotal - len(p.records) - p.fetching
			if gap > room {
				gap = room
			}
			p.mu.Unlock()
			if gap <= 0 {
				backoff = 200 * time.Millisecond
				break
			}
			got, err := p.fetch(gap)
			if err != nil {
				t := time.NewTimer(backoff)
				select {
				case <-p.ctx.Done():
					t.Stop()
					return
				case <-t.C:
				}
				if backoff < 2*time.Second {
					backoff *= 2
				}
				continue
			}
			if got == 0 {
				t := time.NewTimer(backoff)
				select {
				case <-p.ctx.Done():
					t.Stop()
					return
				case <-t.C:
				}
				if backoff < 2*time.Second {
					backoff *= 2
				}
				continue
			}
			backoff = 200 * time.Millisecond
			// A provider may legally return fewer entries than requested. Pace
			// subsequent fills so a one-entry API cannot become a hot loop.
			if got < gap {
				t := time.NewTimer(200 * time.Millisecond)
				select {
				case <-p.ctx.Done():
					t.Stop()
					return
				case <-t.C:
				}
			}
		}
	}
}

func (p *verificationProxyPool) Acquire(ctx context.Context) (*verificationProxyLease, error) {
	for {
		p.mu.Lock()
		now := time.Now()
		p.pruneLocked(now)
		var chosen *verificationProxyRecord
		for _, r := range p.records {
			if now.Before(r.expires) && r.leases == 0 {
				chosen = r
				break
			}
		}
		if chosen == nil {
			for _, r := range p.records {
				if now.Before(r.expires) && r.leases < p.maxLeases {
					chosen = r
					break
				}
			}
		}
		if chosen != nil {
			chosen.leases++
			p.requestRefillLocked(now)
			p.signalLocked()
			p.mu.Unlock()
			return &verificationProxyLease{pool: p, record: chosen}, nil
		}
		p.requestRefillLocked(now)
		wait := p.notify
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-p.ctx.Done():
			return nil, p.ctx.Err()
		case <-wait:
		}
	}
}

func (l *verificationProxyLease) Endpoint() *proxyfetch.Endpoint {
	if l == nil || l.record == nil {
		return nil
	}
	return &l.record.ep
}
func (l *verificationProxyLease) Valid(minRemaining time.Duration) bool {
	if l == nil || l.pool == nil || l.record == nil {
		return false
	}
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	return time.Now().Add(minRemaining).Before(l.record.expires)
}
func (l *verificationProxyLease) Close() {
	if l == nil || l.pool == nil {
		return
	}
	l.once.Do(func() {
		l.pool.mu.Lock()
		if l.record.leases > 0 {
			l.record.leases--
		}
		l.pool.requestRefillLocked(time.Now())
		l.pool.signalLocked()
		l.pool.mu.Unlock()
	})
}

// Reject releases this lease and quarantines every record for the same
// host:port. A provider may return duplicate rows, so expiring only the leased
// record would allow the retry to select the identical failed endpoint again.
func (l *verificationProxyLease) Reject() {
	if l == nil || l.pool == nil || l.record == nil {
		return
	}
	l.once.Do(func() {
		l.pool.mu.Lock()
		now := time.Now()
		key := l.record.ep.SafeAddress()
		if l.pool.quarantine == nil {
			l.pool.quarantine = make(map[string]time.Time)
		}
		cooldown := l.pool.ttl / 2
		if cooldown < 5*time.Second {
			cooldown = 5 * time.Second
		}
		if cooldown > 30*time.Second {
			cooldown = 30 * time.Second
		}
		l.pool.quarantine[key] = now.Add(cooldown)
		for _, record := range l.pool.records {
			if record.ep.SafeAddress() == key {
				record.expires = now
			}
		}
		if l.record.leases > 0 {
			l.record.leases--
		}
		l.pool.rejected++
		l.pool.pruneLocked(now)
		l.pool.requestRefillLocked(now)
		l.pool.signalLocked()
		l.pool.mu.Unlock()
	})
}

func (p *verificationProxyPool) Snapshot() verificationProxySnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	p.pruneLocked(now)
	s := verificationProxySnapshot{Total: len(p.records), Fetching: p.fetching, Fetches: p.fetches, Expired: p.expired, Duplicates: p.duplicates, Rejected: p.rejected}
	unique := make(map[string]struct{}, len(p.records))
	for _, r := range p.records {
		if now.Before(r.expires) {
			unique[r.ep.SafeAddress()] = struct{}{}
			if r.leases == 0 {
				s.Idle++
			} else {
				s.InUse++
				s.Leases += r.leases
			}
		}
	}
	s.Unique = len(unique)
	return s
}
