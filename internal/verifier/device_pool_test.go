package verifier

import (
	"context"
	"reflect"
	"testing"
	"time"
)

func TestSnapshotSeparatesRegisteringFromInUse(t *testing.T) {
	p := &Pool{notify: make(chan struct{}), devices: []*device{{slot: 1, inUse: true, registering: true}}}
	s := p.Snapshot()
	if s.Registering != 1 || s.InUse != 0 || s.Registered != 0 || s.Available != 0 {
		t.Fatalf("snapshot=%+v", s)
	}
}

func TestAvailableMeansHealthyRegisteredAndIdleIsSeparate(t *testing.T) {
	p, err := NewPool(Config{Root: t.TempDir(), Capacity: 1, Mock: true, HeaderMaxUses: 2, HeaderTTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	l, err := p.Acquire(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	s := p.Snapshot()
	if s.Available != 1 || s.Registered != 1 || s.InUse != 1 || s.Idle != 0 || s.Registering != 0 {
		t.Fatalf("leased snapshot=%+v", s)
	}
	if _, err = l.Identity(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err = l.Identity(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if l.dev.headerUses != 2 {
		t.Fatalf("header uses=%d", l.dev.headerUses)
	}
	l.Close()
	s = p.Snapshot()
	if s.Available != 1 || s.Idle != 1 || s.InUse != 0 {
		t.Fatalf("idle snapshot=%+v", s)
	}
}

func TestInvalidateHeadersKeepsRegisteredDevice(t *testing.T) {
	p, err := NewPool(Config{Root: t.TempDir(), Capacity: 1, Mock: true, HeaderMaxUses: 15, HeaderTTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	l, err := p.Acquire(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if _, err = l.Identity(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	state := l.dev.state
	l.InvalidateHeaders()
	if l.dev.identity != nil || l.dev.headerUses != 0 || !l.dev.headerExpiry.IsZero() {
		t.Fatalf("cached headers were not invalidated: %+v", l.dev)
	}
	if !reflect.DeepEqual(l.dev.state, state) || l.dev.retired {
		t.Fatal("registered device state changed while invalidating headers")
	}
	if _, err = l.Identity(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if l.dev.headerUses != 1 {
		t.Fatalf("fresh headers were not loaded: uses=%d", l.dev.headerUses)
	}
}
