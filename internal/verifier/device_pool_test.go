package verifier

import (
	"context"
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
