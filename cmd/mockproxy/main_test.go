package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestProviderBatchAndFailure(t *testing.T) {
	f := &fixture{proxyAddress: "127.0.0.1:19091", proxyFailFirst: 1}
	handler := f.handler()
	for i, tc := range []struct {
		path          string
		status, lines int
	}{{"/proxies?num=3", 503, 0}, {"/proxies?num=3", 200, 3}, {"/proxies?num=1001", 400, 0}, {"/proxies?num=0", 400, 0}, {"/proxies?num=bad", 400, 0}, {"/proxies", 200, 1}} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest("GET", tc.path, nil))
		if rec.Code != tc.status {
			t.Errorf("case%d status=%d want%d", i, rec.Code, tc.status)
		}
		if tc.lines > 0 {
			lines := strings.Split(strings.TrimSpace(rec.Body.String()), "\n")
			if len(lines) != tc.lines {
				t.Errorf("case%d lines=%d", i, len(lines))
			}
		}
	}
}

func TestTargetFailureThenRecovery(t *testing.T) {
	f := &fixture{failFirst: 1, targetStatus: 200}
	for _, want := range []int{503, 200} {
		rec := httptest.NewRecorder()
		f.handler().ServeHTTP(rec, httptest.NewRequest("GET", "/target", nil))
		if rec.Code != want {
			t.Errorf("status=%d want%d", rec.Code, want)
		}
	}
	if f.targetRequests.Load() != 2 || f.peakTargets.Load() != 1 || f.activeTargets.Load() != 0 {
		t.Fatal("incorrect target counters")
	}
}

func TestSocksTunnelAndRejections(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "real tunnel") }))
	defer target.Close()
	f := &fixture{connections: make(map[net.Conn]struct{})}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	done := make(chan struct{})
	go func() { _ = f.serveSocks(l, &wg); close(done) }()
	defer func() { l.Close(); f.closeConnections(); <-done; wg.Wait() }()
	connect := func() net.Conn {
		c, err := net.DialTimeout("tcp", l.Addr().String(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		return c
	}
	t.Run("actual HTTP over CONNECT", func(t *testing.T) {
		c := connect()
		defer c.Close()
		if _, err := c.Write([]byte{5, 1, 0}); err != nil {
			t.Fatal(err)
		}
		var auth [2]byte
		if _, err := io.ReadFull(c, auth[:]); err != nil {
			t.Fatal(err)
		}
		if auth != [2]byte{5, 0} {
			t.Fatalf("auth=%v", auth)
		}
		host, port, err := net.SplitHostPort(strings.TrimPrefix(target.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		p, _ := strconv.Atoi(port)
		req := []byte{5, 1, 0, 1}
		req = append(req, net.ParseIP(host).To4()...)
		req = binary.BigEndian.AppendUint16(req, uint16(p))
		if _, err := c.Write(req); err != nil {
			t.Fatal(err)
		}
		var reply [10]byte
		if _, err := io.ReadFull(c, reply[:]); err != nil {
			t.Fatal(err)
		}
		if reply[1] != 0 {
			t.Fatalf("reply=%v", reply)
		}
		if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: local\r\nConnection: close\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != "real tunnel" {
			t.Fatalf("body=%q", data)
		}
	})
	t.Run("no supported auth", func(t *testing.T) {
		c := connect()
		defer c.Close()
		c.Write([]byte{5, 1, 2})
		var response [2]byte
		if _, err := io.ReadFull(c, response[:]); err != nil {
			t.Fatal(err)
		}
		if response != [2]byte{5, 255} {
			t.Fatalf("response=%v", response)
		}
	})
	t.Run("nonloopback forbidden", func(t *testing.T) {
		c := connect()
		defer c.Close()
		c.Write([]byte{5, 1, 0})
		var auth [2]byte
		io.ReadFull(c, auth[:])
		c.Write([]byte{5, 1, 0, 1, 8, 8, 8, 8, 0, 80})
		var response [10]byte
		if _, err := io.ReadFull(c, response[:]); err != nil {
			t.Fatal(err)
		}
		if response[1] != 2 {
			t.Fatalf("response=%v", response)
		}
	})
}

func TestLoopbackOnly(t *testing.T) {
	for _, s := range []string{"127.0.0.1:0", "[::1]:1234"} {
		if err := loopbackListenAddress(s); err != nil {
			t.Error(err)
		}
	}
	for _, s := range []string{"0.0.0.0:8080", ":80", "localhost:80", "8.8.8.8:80"} {
		if err := loopbackListenAddress(s); err == nil {
			t.Errorf("accepted %s", s)
		}
	}
}

func TestTargetQueryDelayAndTCPResetThroughSocks(t *testing.T) {
	f := &fixture{delay: time.Second, targetResetFirst: 1, targetStatus: 200, connections: make(map[net.Conn]struct{})}
	target := httptest.NewServer(f.handler())
	defer target.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	done := make(chan struct{})
	go func() { _ = f.serveSocks(listener, &wg); close(done) }()
	defer func() { listener.Close(); f.closeConnections(); <-done; wg.Wait() }()
	proxyURL, _ := url.Parse("socks5://" + listener.Addr().String())
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL), DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 3 * time.Second}
	resp, err := client.Get(target.URL + "/target?delay=0s")
	if resp != nil {
		resp.Body.Close()
	}
	if !errors.Is(err, syscall.ECONNRESET) {
		t.Fatalf("expected real TCP reset through SOCKS5, got %v", err)
	}
	if f.targetResets.Load() != 1 {
		t.Fatalf("reset count=%d", f.targetResets.Load())
	}
	started := time.Now()
	resp, err = client.Get(target.URL + "/target?delay=0s")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("recovery status=%d", resp.StatusCode)
	}
	if time.Since(started) > 500*time.Millisecond {
		t.Fatalf("delay=0s did not override fixture delay: %s", time.Since(started))
	}
}

func TestInvalidTargetDelay(t *testing.T) {
	f := &fixture{targetStatus: 200}
	for _, delay := range []string{"-1s", "3m", "bad"} {
		rec := httptest.NewRecorder()
		f.handler().ServeHTTP(rec, httptest.NewRequest("GET", "/target?delay="+delay, nil))
		if rec.Code != 400 {
			t.Errorf("delay=%s status=%d", delay, rec.Code)
		}
	}
	if f.targetRequests.Load() != 0 {
		t.Fatal("invalid delay reached target counter")
	}
}

func TestTargetTimingStats(t *testing.T) {
	f := &fixture{delay: 10 * time.Millisecond, targetStatus: 200}
	handler := f.handler()
	readStats := func() map[string]float64 {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest("GET", "/stats", nil))
		values := make(map[string]float64)
		if err := json.Unmarshal(rec.Body.Bytes(), &values); err != nil {
			t.Fatal(err)
		}
		return values
	}
	if stats := readStats(); stats["first_target_unix_ms"] != 0 || stats["target_wall_ms"] != 0 || stats["target_start_spread_ms"] != 0 {
		t.Fatalf("nonzero initial stats: %+v", stats)
	}
	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest("GET", "/target", nil))
		if rec.Code != 200 {
			t.Fatal(rec.Code)
		}
	}
	stats := readStats()
	if stats["target_requests"] != 2 || stats["active_targets"] != 0 {
		t.Fatalf("invalid counters: %+v", stats)
	}
	if stats["first_target_unix_ms"] <= 0 || stats["last_target_start_unix_ms"] < stats["first_target_unix_ms"] || stats["last_target_end_unix_ms"] < stats["last_target_start_unix_ms"] {
		t.Fatalf("timestamps out of order: %+v", stats)
	}
	if stats["target_start_spread_ms"] < 9 || stats["target_wall_ms"] < 19 || stats["target_wall_ms"] <= stats["target_start_spread_ms"] {
		t.Fatalf("invalid timing: %+v", stats)
	}
}
