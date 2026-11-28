package proxyfetch

import (
	"context"
	"math"
	"sync"
	"testing"
	"time"
)

func TestProxyDialAndSOCKSHandshakeAreSeparated(t *testing.T) {
	ep, _ := socksFixture(t, "slow_socks", "")
	status, timing, err := VisitDetailedWithOptions(context.Background(), ep, "http://example.invalid", nil, VisitOptions{})
	if err != nil || status != 200 {
		t.Fatalf("SOCKS fixture failed: %d %v", status, err)
	}
	if timing.ProxyDialMS <= 0 || timing.SocksHandshakeMS < 40 || timing.ConnectMS < timing.SocksHandshakeMS {
		t.Fatalf("missing stage separation: %+v", timing)
	}
	if math.Abs(timing.ConnectMS-timing.ProxyDialMS-timing.SocksHandshakeMS) > 0.000001 {
		t.Fatalf("connect split does not sum: %+v", timing)
	}
	t.Logf("local proxy TCP %.3fms; injected SOCKS handshake %.3fms; total connect %.3fms", timing.ProxyDialMS, timing.SocksHandshakeMS, timing.ConnectMS)
}

func TestSplitConnectAccumulatesRedirectsAndCancellation(t *testing.T) {
	ep, _ := socksFixture(t, "timing", "")
	status, timing, err := VisitDetailedWithOptions(context.Background(), ep, "http://example.invalid/", nil, VisitOptions{})
	if err != nil || status != 200 || timing.SocksHandshakeMS < 30 || timing.ProxyDialMS <= 0 {
		t.Fatalf("redirect split missing: %d %+v %v", status, timing, err)
	}
	if math.Abs(timing.ConnectMS-timing.ProxyDialMS-timing.SocksHandshakeMS) > 0.000001 {
		t.Fatal("redirect split does not sum")
	}
	stall, _ := socksFixture(t, "stall", "")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, timing, err = VisitDetailedWithOptions(ctx, stall, "http://example.invalid/", nil, VisitOptions{})
	if ErrorCode(err) != "timeout" || timing.SocksHandshakeMS < 30 || timing.ProxyDialMS <= 0 {
		t.Fatalf("canceled handshake split missing: %+v %v", timing, err)
	}
}

func TestPendingForwardDialSettlesAtFreeze(t *testing.T) {
	started := time.Now().Add(-100 * time.Millisecond)
	recorder := timingRecorder{connectStarted: started, proxyDialStarted: started.Add(10 * time.Millisecond)}
	timing := recorder.finish(started)
	if timing.ProxyDialMS < 80 || timing.ConnectMS < 90 || math.Abs(timing.SocksHandshakeMS-10) > 0.000001 {
		t.Fatalf("pending forward dial wrongly counted as SOCKS: %+v", timing)
	}
	dialMS, connectMS := recorder.proxyDialMS, recorder.connectMS
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); recorder.proxyDialStart(); recorder.proxyDialDone(); recorder.connectDone() }()
	}
	wg.Wait()
	if recorder.proxyDialMS != dialMS || recorder.connectMS != connectMS {
		t.Fatal("late callbacks changed frozen split")
	}
}
