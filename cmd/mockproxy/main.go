// Command mockproxy provides an explicitly local HTTP target, proxy-provider
// endpoint, and real SOCKS5 CONNECT listener for repeatable integration tests.
package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type fixture struct {
	proxyAddress                                                 string
	delay                                                        time.Duration
	failFirst, proxyFailFirst, targetResetFirst                  uint64
	targetStatus                                                 int
	targetRequests, providerRequests, activeTargets, peakTargets atomic.Uint64
	socksTotal, activeSocks, peakSocks, targetResets             atomic.Uint64
	mu                                                           sync.Mutex
	connections                                                  map[net.Conn]struct{}
	stopping                                                     bool
	firstTargetStart, lastTargetStart, lastTargetEnd             atomic.Int64
}

func main() {
	if err := run(); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

func run() error {
	httpAddr := flag.String("http", "127.0.0.1:19090", "loopback HTTP listener for /proxies, /target, /stats")
	socksAddr := flag.String("socks", "127.0.0.1:19091", "loopback SOCKS5 listener")
	delay := flag.Duration("delay", 2*time.Second, "per-target delay (keep tasks active for concurrency verification)")
	failFirst := flag.Uint64("fail-first", 0, "first N target requests return 503, then target-status")
	providerFailFirst := flag.Uint64("proxy-fail-first", 0, "first N /proxies requests return 503")
	targetResetFirst := flag.Uint64("target-reset-first", 0, "first N /target requests reset their TCP connection before any response")
	targetStatus := flag.Int("target-status", 200, "HTTP status returned by /target after fail-first requests")
	flag.Parse()
	if *delay < 0 || *targetStatus < 200 || *targetStatus > 599 {
		return errors.New("delay must be nonnegative and target-status must be 200..599")
	}
	// This fixture is deliberately not configurable as an open public proxy.
	if err := loopbackListenAddress(*httpAddr); err != nil {
		return fmt.Errorf("http: %w", err)
	}
	if err := loopbackListenAddress(*socksAddr); err != nil {
		return fmt.Errorf("socks: %w", err)
	}
	sl, err := net.Listen("tcp", *socksAddr)
	if err != nil {
		return err
	}
	defer sl.Close()
	hl, err := net.Listen("tcp", *httpAddr)
	if err != nil {
		return err
	}
	defer hl.Close()
	f := &fixture{proxyAddress: sl.Addr().String(), delay: *delay, failFirst: *failFirst, proxyFailFirst: *providerFailFirst, targetResetFirst: *targetResetFirst, targetStatus: *targetStatus, connections: make(map[net.Conn]struct{})}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv := &http.Server{Handler: f.handler(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	errorsCh := make(chan error, 2)
	var wg sync.WaitGroup
	go func() { errorsCh <- srv.Serve(hl) }()
	go func() { errorsCh <- f.serveSocks(sl, &wg) }()
	info := map[string]any{"proxy_api_url": "http://" + hl.Addr().String() + "/proxies", "target_url": "http://" + hl.Addr().String() + "/target", "stats_url": "http://" + hl.Addr().String() + "/stats", "socks5": sl.Addr().String(), "pid": os.Getpid(), "delay": f.delay.String(), "target_reset_first": f.targetResetFirst}
	data, _ := json.Marshal(info)
	fmt.Println(string(data))
	select {
	case <-ctx.Done():
	case err = <-errorsCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			stop()
		} else {
			err = nil
		}
	}
	stop()
	_ = sl.Close()
	f.closeConnections()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if e := srv.Shutdown(shutdownCtx); e != nil {
		_ = srv.Close()
		if err == nil {
			err = e
		}
	}
	wg.Wait()
	return err
}

func loopbackListenAddress(address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return errors.New("listener must use a literal loopback IP (127.0.0.1 or ::1)")
	}
	return nil
}

func (f *fixture) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/proxies", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		n := f.providerRequests.Add(1)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if n <= f.proxyFailFirst {
			http.Error(w, "fixture: transient proxy API error", http.StatusServiceUnavailable)
			return
		}
		count := 1
		if raw := r.URL.Query().Get("num"); raw != "" {
			var err error
			count, err = strconv.Atoi(raw)
			if err != nil || count < 1 || count > 1000 {
				http.Error(w, "num must be 1..1000", http.StatusBadRequest)
				return
			}
		}
		for i := 0; i < count; i++ {
			fmt.Fprintln(w, f.proxyAddress)
		}
	})
	mux.HandleFunc("/target", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		delay := f.delay
		if raw := r.URL.Query().Get("delay"); raw != "" {
			var err error
			delay, err = time.ParseDuration(raw)
			if err != nil || delay < 0 || delay > 2*time.Minute {
				http.Error(w, "delay must be 0s..2m", http.StatusBadRequest)
				return
			}
		}
		started := time.Now().UnixNano()
		updateMin(&f.firstTargetStart, started)
		updateMax(&f.lastTargetStart, started)
		defer func() { updateMax(&f.lastTargetEnd, time.Now().UnixNano()) }()
		n := f.targetRequests.Add(1)
		active := f.activeTargets.Add(1)
		bumpPeak(&f.peakTargets, active)
		defer f.activeTargets.Add(^uint64(0))
		if n <= f.targetResetFirst {
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "fixture requires HTTP hijacking for reset injection", http.StatusInternalServerError)
				return
			}
			conn, _, err := hijacker.Hijack()
			if err != nil {
				return
			}
			if tcp, ok := conn.(*net.TCPConn); ok {
				if tcp.SetLinger(0) == nil {
					f.targetResets.Add(1)
				}
			}
			_ = conn.Close()
			return
		}
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-r.Context().Done():
			return
		case <-timer.C:
		}
		status := f.targetStatus
		if n <= f.failFirst {
			status = http.StatusServiceUnavailable
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		fmt.Fprintf(w, "local SOCKS5 target: request=%d status=%d\n", n, status)
		// Flush before marking the handler complete so target_wall_ms includes
		// handing its final response bytes to the TCP transport, not only buffering.
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	})
	mux.HandleFunc("/stats", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		first, last, end := f.firstTargetStart.Load(), f.lastTargetStart.Load(), f.lastTargetEnd.Load()
		spread, wall := float64(0), float64(0)
		if first > 0 && last >= first {
			spread = float64(last-first) / float64(time.Millisecond)
		}
		if first > 0 && end >= first {
			wall = float64(end-first) / float64(time.Millisecond)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"provider_requests": f.providerRequests.Load(), "target_requests": f.targetRequests.Load(), "active_targets": f.activeTargets.Load(), "peak_targets": f.peakTargets.Load(), "socks_total": f.socksTotal.Load(), "active_socks": f.activeSocks.Load(), "peak_socks": f.peakSocks.Load(), "target_resets": f.targetResets.Load(), "first_target_unix_ms": first / int64(time.Millisecond), "last_target_start_unix_ms": last / int64(time.Millisecond), "last_target_end_unix_ms": end / int64(time.Millisecond), "target_start_spread_ms": spread, "target_wall_ms": wall})
	})
	return mux
}

func updateMin(field *atomic.Int64, value int64) {
	for old := field.Load(); old == 0 || value < old; old = field.Load() {
		if field.CompareAndSwap(old, value) {
			return
		}
	}
}
func updateMax(field *atomic.Int64, value int64) {
	for old := field.Load(); value > old; old = field.Load() {
		if field.CompareAndSwap(old, value) {
			return
		}
	}
}

func bumpPeak(peak *atomic.Uint64, value uint64) {
	for old := peak.Load(); value > old; old = peak.Load() {
		if peak.CompareAndSwap(old, value) {
			return
		}
	}
}

func (f *fixture) serveSocks(l net.Listener, wg *sync.WaitGroup) error {
	for {
		c, err := l.Accept()
		if err != nil {
			return err
		}
		f.mu.Lock()
		if f.stopping {
			f.mu.Unlock()
			_ = c.Close()
			continue
		}
		f.connections[c] = struct{}{}
		wg.Add(1)
		f.mu.Unlock()
		go func() {
			defer wg.Done()
			defer c.Close()
			defer func() { f.mu.Lock(); delete(f.connections, c); f.mu.Unlock() }()
			f.socksTotal.Add(1)
			active := f.activeSocks.Add(1)
			bumpPeak(&f.peakSocks, active)
			defer f.activeSocks.Add(^uint64(0))
			f.handleSocks(c)
		}()
	}
}

func (f *fixture) closeConnections() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopping = true
	for c := range f.connections {
		_ = c.Close()
	}
}

func (f *fixture) handleSocks(c net.Conn) {
	// RFC 1928, no-auth CONNECT only. Bound the handshake and dial, not the
	// actual data transfer; target/server request contexts bound the latter.
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	var greeting [2]byte
	if _, err := io.ReadFull(c, greeting[:]); err != nil || greeting[0] != 5 || greeting[1] == 0 {
		return
	}
	methods := make([]byte, int(greeting[1]))
	if _, err := io.ReadFull(c, methods); err != nil {
		return
	}
	noAuth := false
	for _, m := range methods {
		if m == 0 {
			noAuth = true
			break
		}
	}
	if !noAuth {
		_, _ = c.Write([]byte{5, 255})
		return
	}
	if _, err := c.Write([]byte{5, 0}); err != nil {
		return
	}
	var head [4]byte
	if _, err := io.ReadFull(c, head[:]); err != nil || head[0] != 5 || head[2] != 0 {
		return
	}
	if head[1] != 1 {
		reply(c, 7)
		return
	}
	host, err := readHost(c, head[3])
	if err != nil {
		reply(c, 8)
		return
	}
	var port [2]byte
	if _, err := io.ReadFull(c, port[:]); err != nil {
		return
	}
	// Resolving arbitrary names here would turn the fixture into an SSRF proxy.
	// Permit only literal loopback addresses and the exact local-host name.
	ip := net.ParseIP(host)
	if strings.EqualFold(host, "localhost") {
		host = "127.0.0.1"
		ip = net.ParseIP(host)
	}
	if ip == nil || !ip.IsLoopback() {
		reply(c, 2)
		return
	}
	address := net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(port[:]))))
	upstream, err := net.DialTimeout("tcp", address, 5*time.Second)
	if err != nil {
		reply(c, 5)
		return
	}
	defer upstream.Close()
	if err := reply(c, 0); err != nil {
		return
	}
	_ = c.SetDeadline(time.Time{})
	done := make(chan struct{})
	go func() { _, _ = io.Copy(upstream, c); _ = upstream.Close(); close(done) }()
	_, readErr := io.Copy(c, upstream)
	// Preserve upstream RST as RST across the fixture tunnel. A plain Close
	// would hide the injected failure as EOF from the SOCKS5 client.
	if errors.Is(readErr, syscall.ECONNRESET) {
		if tcp, ok := c.(*net.TCPConn); ok {
			_ = tcp.SetLinger(0)
		}
	}
	_ = c.Close()
	_ = upstream.Close()
	<-done
}

func readHost(r io.Reader, kind byte) (string, error) {
	switch kind {
	case 1:
		b := make([]byte, 4)
		_, err := io.ReadFull(r, b)
		return net.IP(b).String(), err
	case 4:
		b := make([]byte, 16)
		_, err := io.ReadFull(r, b)
		return net.IP(b).String(), err
	case 3:
		var n [1]byte
		if _, err := io.ReadFull(r, n[:]); err != nil {
			return "", err
		}
		if n[0] == 0 {
			return "", errors.New("empty hostname")
		}
		b := make([]byte, int(n[0]))
		_, err := io.ReadFull(r, b)
		return string(b), err
	default:
		return "", errors.New("unsupported address type")
	}
}

func reply(c net.Conn, status byte) error {
	_, err := c.Write([]byte{5, status, 0, 1, 127, 0, 0, 1, 0, 0})
	return err
}
