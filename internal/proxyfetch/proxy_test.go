package proxyfetch

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	cases := []struct {
		name, body, host string
		port             int
		user, pass       string
	}{
		{"plain", "127.0.0.1:1080", "127.0.0.1", 1080, "", ""},
		{"auth", "proxy.example:1080:user:secret:tail", "proxy.example", 1080, "user", "secret:tail"},
		{"url", "socks5h://name:p%40ss@proxy.example:1080", "proxy.example", 1080, "name", "p@ss"},
		{"ipv6", "socks5://[::1]:1080", "::1", 1080, "", ""},
		{"ipv6 plain", "[::1]:1080", "::1", 1080, "", ""},
		{"json", `{"data":[{"ip":"127.0.0.1","port":1081,"username":"u","password":"p"}]}`, "127.0.0.1", 1081, "u", "p"},
		{"json text", `{"data":"127.0.0.1:1082"}`, "127.0.0.1", 1082, "", ""},
		{"lines", "\r\n127.0.0.1:1083\r\n127.0.0.1:1084\r\n", "127.0.0.1", 1083, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Parse([]byte(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			if got.Host != tc.host || got.Port != tc.port || got.Username != tc.user || got.Password != tc.pass {
				t.Fatalf("wrong parsed fields: %#v", got)
			}
			if strings.Contains(got.SafeAddress(), "@") {
				t.Fatal("safe address leaks credentials")
			}
		})
	}
	for _, raw := range []string{"", "secret", "127.0.0.1:0", "bad host:1080", "http://user:secret@host:1", `{"error":"secret"}`, `{"host":"ok","port":99999}`, "socks5://user:secret@host:1/path"} {
		_, err := Parse([]byte(raw))
		if err == nil {
			t.Fatalf("expected error for %q", raw)
		}
		if strings.Contains(err.Error(), "secret") {
			t.Fatal("error leaked input")
		}
	}
}

func TestParseBatch(t *testing.T) {
	for _, body := range []string{
		"127.0.0.1:1001\r\n127.0.0.1:1002\n127.0.0.1:1003\n",
		`{"data":[{"ip":"127.0.0.1","port":1001},{"ip":"127.0.0.1","port":1002},{"ip":"127.0.0.1","port":1003}]}`,
		`["127.0.0.1:1001","127.0.0.1:1002","127.0.0.1:1003"]`,
	} {
		got, err := ParseBatch([]byte(body), 2)
		if err != nil || len(got) != 2 || got[1].Port != 1002 {
			t.Fatalf("batch parse: %v %#v", err, got)
		}
	}
}

func TestFetchBatchUpdatesOnlyExistingNum(t *testing.T) {
	var want string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("num"); got != want {
			t.Errorf("num=%q want %q", got, want)
		}
		fmt.Fprint(w, "127.0.0.1:1001\n127.0.0.1:1002\n")
	}))
	defer srv.Close()
	want = "2"
	got, err := FetchBatch(context.Background(), srv.URL+"?num=200&token=secret", 2)
	if err != nil || len(got) != 2 {
		t.Fatalf("fetch batch: %v %#v", err, got)
	}
	want = ""
	if _, err := FetchBatch(context.Background(), srv.URL, 2); err != nil {
		t.Fatal(err)
	}
	want = "1000"
	if _, err := FetchBatch(context.Background(), srv.URL+"?num=200", 2000); err != nil {
		t.Fatal(err)
	}
}

func TestProviderFailuresRedacted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403); fmt.Fprint(w, "provider-secret") }))
	defer srv.Close()
	_, err := Fetch(context.Background(), srv.URL+"?token=provider-secret")
	if ErrorCode(err) != "proxy_fetch" || strings.Contains(err.Error(), "provider-secret") {
		t.Fatalf("unsafe error: %v", err)
	}
	large := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, strings.Repeat("x", maxProviderBytes+1)) }))
	defer large.Close()
	if _, err := Fetch(context.Background(), large.URL); ErrorCode(err) != "proxy_parse" {
		t.Fatalf("expected size failure: %v", err)
	}
}

// socksFixture handles SOCKS5 handshakes and can either return an HTTP response
// or tunnel to a real test endpoint. It records the domain supplied to SOCKS,
// proving the client did not resolve the target locally.
func socksFixture(t *testing.T, mode, upstream string) (Endpoint, <-chan string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	seen := make(chan string, 10)
	var mu sync.Mutex
	conns := map[net.Conn]bool{}
	done := make(chan struct{})
	t.Cleanup(func() {
		close(done)
		ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for c := range conns {
			c.Close()
		}
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns[c] = true
			mu.Unlock()
			go func(c net.Conn) {
				defer func() { c.Close(); mu.Lock(); delete(conns, c); mu.Unlock() }()
				c.SetDeadline(time.Now().Add(5 * time.Second))
				h := make([]byte, 2)
				if _, err := io.ReadFull(c, h); err != nil {
					return
				}
				methods := make([]byte, int(h[1]))
				if _, err := io.ReadFull(c, methods); err != nil {
					return
				}
				if mode == "stall" {
					<-done
					return
				}
				if mode == "method_eof" {
					return
				}
				if mode == "method_partial" {
					c.Write([]byte{5})
					return
				}
				if mode == "method_rst" {
					if tcp, ok := c.(*net.TCPConn); ok {
						tcp.SetLinger(0)
					}
					return
				}
				if mode == "auth" {
					c.Write([]byte{5, 2})
					if _, err := io.ReadFull(c, h); err != nil {
						return
					}
					user := make([]byte, int(h[1]))
					io.ReadFull(c, user)
					one := []byte{0}
					io.ReadFull(c, one)
					pass := make([]byte, int(one[0]))
					io.ReadFull(c, pass)
					c.Write([]byte{1, 1})
					return
				}
				c.Write([]byte{5, 0})
				head := make([]byte, 4)
				if _, err := io.ReadFull(c, head); err != nil {
					return
				}
				var host string
				switch head[3] {
				case 1:
					v := make([]byte, 4)
					if _, err := io.ReadFull(c, v); err != nil {
						return
					}
					host = net.IP(v).String()
				case 3:
					b := []byte{0}
					if _, err := io.ReadFull(c, b); err != nil {
						return
					}
					v := make([]byte, int(b[0]))
					if _, err := io.ReadFull(c, v); err != nil {
						return
					}
					host = string(v)
				case 4:
					v := make([]byte, 16)
					if _, err := io.ReadFull(c, v); err != nil {
						return
					}
					host = net.IP(v).String()
				default:
					return
				}
				port := make([]byte, 2)
				if _, err := io.ReadFull(c, port); err != nil {
					return
				}
				_ = binary.BigEndian.Uint16(port)
				if mode == "connect_eof" {
					return
				}
				if mode == "connect_partial" {
					c.Write([]byte{5, 0, 0})
					return
				}
				if mode == "bound_partial" {
					c.Write([]byte{5, 0, 0, 1, 127})
					return
				}
				if mode == "connect_reject" {
					c.Write([]byte{5, 5, 0, 1})
					return
				}
				select {
				case seen <- host:
				default:
				}
				if mode == "timing" {
					time.Sleep(20 * time.Millisecond)
				}
				if mode == "slow_socks" {
					time.Sleep(50 * time.Millisecond)
				}
				c.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0})
				if upstream != "" {
					target, err := net.DialTimeout("tcp", upstream, time.Second)
					if err != nil {
						return
					}
					defer target.Close()
					go io.Copy(target, c)
					io.Copy(c, target)
					return
				}
				req, err := http.ReadRequest(bufio.NewReader(c))
				if err != nil {
					return
				}
				req.Body.Close()
				if mode == "timing" {
					time.Sleep(20 * time.Millisecond)
					if req.URL.Path != "/final" {
						fmt.Fprint(c, "HTTP/1.1 302 Found\r\nLocation: /final\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
						return
					}
				}
				if mode == "reset" {
					if tcp, ok := c.(*net.TCPConn); ok {
						tcp.SetLinger(0)
					}
					return
				}
				status := 200
				if mode == "forbidden" {
					status = 403
				}
				fmt.Fprintf(c, "HTTP/1.1 %d Test\r\nContent-Length: 2\r\nConnection: close\r\n\r\nOK", status)
			}(c)
		}
	}()
	addr := ln.Addr().(*net.TCPAddr)
	return Endpoint{Host: "127.0.0.1", Port: addr.Port}, seen
}

func TestVisitSOCKSRemoteDNSAndStatus(t *testing.T) {
	ep, seen := socksFixture(t, "", "")
	var stages []string
	status, err := Visit(context.Background(), ep, "http://must-not-resolve.invalid/path", func(s string) { stages = append(stages, s) })
	if err != nil || status != 200 {
		t.Fatalf("visit: %d %v", status, err)
	}
	select {
	case host := <-seen:
		if host != "must-not-resolve.invalid" {
			t.Fatal(host)
		}
	case <-time.After(time.Second):
		t.Fatal("missing SOCKS request")
	}
	if strings.Join(stages, ",") != "connecting,requesting" {
		t.Fatal(stages)
	}
	bad, _ := socksFixture(t, "forbidden", "")
	status, err = Visit(context.Background(), bad, "http://example.invalid", nil)
	if status != 403 || ErrorCode(err) != "http_status" {
		t.Fatalf("HTTP error: %d %v", status, err)
	}
}

func TestVisitAuthResetAndCancellation(t *testing.T) {
	auth, _ := socksFixture(t, "auth", "")
	auth.Username = "private-user"
	auth.Password = "private-password"
	_, err := Visit(context.Background(), auth, "http://example.invalid", nil)
	if ErrorCode(err) != "proxy_auth" || strings.Contains(err.Error(), "private-") {
		t.Fatalf("auth error: %v (%s)", err, ErrorCode(err))
	}
	reset, _ := socksFixture(t, "reset", "")
	_, err = Visit(context.Background(), reset, "http://example.invalid", nil)
	if ErrorCode(err) != "connection_reset" && ErrorCode(err) != "connection_closed" {
		t.Fatalf("reset error: %v (%s)", err, ErrorCode(err))
	}
	stall, _ := socksFixture(t, "stall", "")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err = Visit(ctx, stall, "http://example.invalid", nil)
	if ErrorCode(err) != "timeout" || time.Since(started) > time.Second {
		t.Fatalf("deadline: %v elapsed %v", err, time.Since(started))
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	_, err = Visit(ctx2, stall, "http://example.invalid", nil)
	if ErrorCode(err) != "canceled" {
		t.Fatal(err)
	}
}

func TestVisitTLSCertificateVerified(t *testing.T) {
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") }))
	defer target.Close()
	ep, _ := socksFixture(t, "", target.Listener.Addr().String())
	_, err := Visit(context.Background(), ep, target.URL, nil)
	if ErrorCode(err) != "tls" {
		t.Fatalf("untrusted TLS accepted: %v (%s)", err, ErrorCode(err))
	}
}

func TestNoDirectFallback(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer target.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	_, err = Visit(context.Background(), Endpoint{Host: "127.0.0.1", Port: port}, target.URL, nil)
	if err == nil || hits.Load() != 0 || ErrorCode(err) != "proxy_connect" {
		t.Fatalf("direct fallback or bad error: hits=%d err=%v", hits.Load(), err)
	}
}

func TestVisitDetailedTimingAndRedirects(t *testing.T) {
	ep, _ := socksFixture(t, "timing", "")
	status, timing, err := VisitDetailed(context.Background(), ep, "http://example.invalid/", nil)
	if err != nil || status != 200 {
		t.Fatalf("detailed visit: status=%d err=%v", status, err)
	}
	// Both redirects have a 20ms SOCKS delay and a 20ms first-byte delay.
	if timing.ConnectMS < 30 || timing.TTFBMS < 30 || timing.TotalMS < 60 || timing.TLSMS != 0 {
		t.Fatalf("redirect stage timings not accumulated: %+v", timing)
	}
	if timing.ConnectMS+timing.TTFBMS > timing.TotalMS+1 {
		t.Fatalf("overlapping stage measurements: %+v", timing)
	}
}

func TestVisitDetailedTimingOnFailures(t *testing.T) {
	ep, _ := socksFixture(t, "stall", "")
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	_, timing, err := VisitDetailed(ctx, ep, "http://example.invalid/", nil)
	if ErrorCode(err) != "timeout" || timing.TotalMS < 20 || timing.ConnectMS < 20 || timing.TTFBMS != 0 {
		t.Fatalf("missing failed connect timing: %+v err=%v", timing, err)
	}
	canceled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	_, timing, err = VisitDetailed(canceled, ep, "http://example.invalid/", nil)
	if ErrorCode(err) != "canceled" || timing.TotalMS <= 0 {
		t.Fatalf("canceled timing: %+v %v", timing, err)
	}
	_, timing, err = VisitDetailed(context.Background(), ep, "not-a-target", nil)
	if ErrorCode(err) != "target_url" || timing.TotalMS <= 0 {
		t.Fatalf("validation timing: %+v %v", timing, err)
	}
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") }))
	defer target.Close()
	tlsProxy, _ := socksFixture(t, "", target.Listener.Addr().String())
	_, timing, err = VisitDetailed(context.Background(), tlsProxy, target.URL, nil)
	if ErrorCode(err) != "tls" || timing.TLSMS <= 0 || timing.ConnectMS <= 0 || timing.TotalMS <= 0 {
		t.Fatalf("TLS failure timing: %+v %v", timing, err)
	}
}

func TestTimingRecorderFreezesLateTraceCallbacks(t *testing.T) {
	var recorder timingRecorder
	recorder.connectStart()
	recorder.tlsStart()
	recorder.wroteRequest(true)
	snapshot := recorder.finish(time.Now().Add(-time.Millisecond))
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			recorder.connectStart()
			recorder.connectDone()
			recorder.tlsStart()
			recorder.tlsDone()
			recorder.wroteRequest(true)
			recorder.firstByte()
		}()
	}
	wg.Wait()
	if recorder.connectMS != snapshot.ConnectMS || recorder.tlsMS != snapshot.TLSMS || recorder.ttfbMS != snapshot.TTFBMS {
		t.Fatal("late callback changed frozen timing")
	}
}
