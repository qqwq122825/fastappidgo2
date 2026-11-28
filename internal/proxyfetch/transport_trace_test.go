package proxyfetch

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTransportTraceEOFStagesAndCleanupOrder(t *testing.T) {
	cases := []struct {
		mode, phase                           string
		methodBytes, connectBytes, boundBytes int
	}{
		{"method_eof", "socks_method_reply", 0, 0, 0},
		{"method_partial", "socks_method_reply", 1, 0, 0},
		{"connect_eof", "socks_connect_reply", 2, 0, 0},
		{"connect_partial", "socks_connect_reply", 2, 3, 0},
		{"bound_partial", "socks_connect_bound_addr", 2, 4, 1},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			ep, _ := socksFixture(t, tc.mode, "")
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, timing, err := VisitDetailedWithOptions(ctx, ep, "http://redacted-target.invalid", nil, VisitOptions{NetworkDiagnostics: true})
			trace := timing.TransportTrace
			if err == nil || trace == nil || trace.FirstError == nil || len(trace.Connections) != 1 {
				t.Fatalf("missing failed trace: %+v err=%v", trace, err)
			}
			failure := trace.FirstError
			socket := trace.Connections[0]
			if failure.Phase != tc.phase || failure.Kind != "eof" || failure.Operation != "read" {
				t.Fatalf("wrong first error: %+v", failure)
			}
			if !socket.GreetingValid || socket.MethodReplyBytes != tc.methodBytes || socket.ConnectReplyBytes != tc.connectBytes || socket.BoundAddressBytes != tc.boundBytes {
				t.Fatalf("incorrect partial-read framing: %+v", socket)
			}
			if failure.LocalCloseBeforeError || failure.SocketDeadlineExpiredBeforeError || failure.ContextError != "" || !failure.DeadlineKnown || failure.DeadlineRemainingMS < 500 {
				t.Fatalf("incorrect local cause attribution: %+v", failure)
			}
			if !socket.LocalCloseObserved || socket.LocalCloseSequence <= failure.Sequence {
				t.Fatalf("cleanup Close must follow observed EOF: socket=%+v failure=%+v", socket, failure)
			}
			encoded, _ := json.Marshal(trace)
			t.Log(string(encoded))
		})
	}
}

func TestTransportTraceResetAndExplicitSOCKSReject(t *testing.T) {
	reset, _ := socksFixture(t, "method_rst", "")
	_, timing, err := VisitDetailedWithOptions(context.Background(), reset, "http://example.invalid", nil, VisitOptions{NetworkDiagnostics: true})
	if err == nil || timing.TransportTrace.FirstError == nil || timing.TransportTrace.FirstError.Kind != "connection_reset" || timing.TransportTrace.FirstError.Phase != "socks_method_reply" {
		t.Fatalf("missing reset evidence: %+v %v", timing.TransportTrace, err)
	}
	reject, _ := socksFixture(t, "connect_reject", "")
	_, timing, err = VisitDetailedWithOptions(context.Background(), reject, "http://example.invalid", nil, VisitOptions{NetworkDiagnostics: true})
	if err == nil || len(timing.TransportTrace.Connections) != 1 {
		t.Fatal("missing SOCKS reject")
	}
	socket := timing.TransportTrace.Connections[0]
	if !socket.ConnectReplyReceived || socket.ConnectReplyCode != 5 || socket.ConnectVersion != 5 || socket.BoundAddressComplete {
		t.Fatalf("wrong explicit reject: %+v", socket)
	}
}

func TestTransportTraceAuthenticationRedaction(t *testing.T) {
	ep, _ := socksFixture(t, "auth", "")
	ep.Username = "private-username-secret"
	ep.Password = "private-password-secret"
	_, timing, err := VisitDetailedWithOptions(context.Background(), ep, "http://private-target.invalid/private-path?token=private-token", nil, VisitOptions{NetworkDiagnostics: true})
	if ErrorCode(err) != "proxy_auth" || timing.TransportTrace == nil {
		t.Fatalf("missing auth error: %+v %v", timing.TransportTrace, err)
	}
	socket := timing.TransportTrace.Connections[0]
	if !socket.MethodReplyReceived || socket.SelectedMethod != 2 || !socket.AuthReplyReceived || socket.AuthVersion != 1 || socket.AuthStatus != 1 || socket.ConnectRequestValid {
		t.Fatalf("wrong auth stage: %+v", socket)
	}
	encoded, _ := json.Marshal(timing.TransportTrace)
	for _, secret := range []string{ep.Username, ep.Password, "private-target", "private-path", "private-token"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatal("trace leaked private input")
		}
	}
}

func TestTransportTraceOriginalContextAndOptionalDefault(t *testing.T) {
	ep, _ := socksFixture(t, "", "")
	_, timing, err := VisitDetailedWithOptions(context.Background(), ep, "http://example.invalid", nil, VisitOptions{})
	if err != nil || timing.TransportTrace != nil {
		t.Fatal("diagnostics must be off by default")
	}
	stall, _ := socksFixture(t, "stall", "")
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	_, timing, err = VisitDetailedWithOptions(ctx, stall, "http://example.invalid", nil, VisitOptions{NetworkDiagnostics: true})
	trace := timing.TransportTrace
	if ErrorCode(err) != "timeout" || trace == nil || !trace.DeadlineKnown || trace.ContextError != "deadline_exceeded" || trace.DeadlineRemainingMS > 1 {
		t.Fatalf("must report original Visit deadline even when transport dial uses WithoutCancel: %+v %v", trace, err)
	}
}

func TestTransportTraceLocalCloseBeforeReadError(t *testing.T) {
	local, peer := net.Pipe()
	defer peer.Close()
	collector := newTransportCollector(context.Background(), time.Now())
	state := collector.beginDial()
	collector.dialDone(state, nil)
	state.state = "method_read"
	conn := &tracedConn{Conn: local, collector: collector, state: state}
	done := make(chan error, 1)
	go func() { _, err := conn.Read(make([]byte, 2)); done <- err }()
	conn.Close()
	err := <-done
	if err == nil {
		t.Fatal("expected closed read")
	}
	trace := collector.finish(safeError("canceled", "请求已取消"))
	if trace.FirstError == nil || !trace.FirstError.LocalCloseBeforeError || trace.Connections[0].LocalCloseSequence >= trace.FirstError.Sequence {
		t.Fatalf("local-first order missing: %+v", trace)
	}
}

func TestTransportTraceFragmentedAuthAndBoundAddressSuccess(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(2 * time.Second))
		greeting := make([]byte, 2)
		if _, err = io.ReadFull(conn, greeting); err != nil {
			done <- err
			return
		}
		methods := make([]byte, int(greeting[1]))
		if _, err = io.ReadFull(conn, methods); err != nil {
			done <- err
			return
		}
		for _, b := range []byte{5, 2} {
			conn.Write([]byte{b})
			time.Sleep(time.Millisecond)
		}
		auth := make([]byte, 2)
		if _, err = io.ReadFull(conn, auth); err != nil {
			done <- err
			return
		}
		username := make([]byte, int(auth[1]))
		io.ReadFull(conn, username)
		length := []byte{0}
		io.ReadFull(conn, length)
		password := make([]byte, int(length[0]))
		io.ReadFull(conn, password)
		if string(username) != "never-log-user" || string(password) != "never-log-password" {
			done <- errors.New("transparent auth changed")
			return
		}
		for _, b := range []byte{1, 0} {
			conn.Write([]byte{b})
			time.Sleep(time.Millisecond)
		}
		connect := make([]byte, 5)
		if _, err = io.ReadFull(conn, connect); err != nil {
			done <- err
			return
		}
		if connect[3] != 3 {
			done <- errors.New("fixture expects domain SOCKS target")
			return
		}
		address := make([]byte, int(connect[4])+2)
		if _, err = io.ReadFull(conn, address); err != nil {
			done <- err
			return
		}
		bound := []byte("never-log-bound")
		response := append([]byte{5, 0, 0, 3, byte(len(bound))}, bound...)
		response = append(response, 0, 0)
		for _, b := range response {
			conn.Write([]byte{b})
			time.Sleep(time.Millisecond)
		}
		req, err := http.ReadRequest(bufio.NewReader(conn))
		if err != nil {
			done <- err
			return
		}
		req.Body.Close()
		fmt.Fprint(conn, "HTTP/1.1 200 OK\r\nContent-Length: 21\r\nConnection: close\r\n\r\nnever-log-body-secret!")
		done <- nil
	}()
	port := listener.Addr().(*net.TCPAddr).Port
	ep := Endpoint{Host: "127.0.0.1", Port: port, Username: "never-log-user", Password: "never-log-password"}
	status, timing, err := VisitDetailedWithOptions(context.Background(), ep, "http://never-log-target.invalid/private-path", nil, VisitOptions{NetworkDiagnostics: true})
	if err != nil || status != 200 {
		t.Fatalf("fragmented fixture failed: %d %v", status, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	trace := timing.TransportTrace
	if trace == nil || trace.Phase != "complete" || trace.FirstError != nil {
		t.Fatalf("success cleanup became failure: %+v", trace)
	}
	socket := trace.Connections[0]
	if !socket.GreetingValid || !socket.MethodReplyReceived || socket.SelectedMethod != 2 || !socket.AuthReplyReceived || !socket.ConnectRequestValid || !socket.ConnectReplyReceived || socket.ConnectReplyCode != 0 || socket.BoundAddressType != 3 || !socket.BoundAddressComplete {
		t.Fatalf("fragmented protocol parsing failed: %+v", socket)
	}
	encoded, _ := json.Marshal(trace)
	for _, secret := range []string{"never-log-user", "never-log-password", "never-log-target", "private-path", "never-log-bound", "never-log-body-secret"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatal("trace leaked payload/credential/address")
		}
	}
}

func TestTransportTraceFreezesAndDeepCopies(t *testing.T) {
	collector := newTransportCollector(context.Background(), time.Now())
	state := collector.beginDial()
	collector.dialDone(state, nil)
	collector.mu.Lock()
	collector.errorLocked(state, "read", io.EOF)
	collector.mu.Unlock()
	snapshot := collector.finish(safeError("connection_closed", "连接提前关闭"))
	before, _ := json.Marshal(snapshot)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			collector.setPhase("tls")
			collector.complete()
			collector.dialDone(state, io.EOF)
			_, _ = json.Marshal(snapshot)
		}()
	}
	wg.Wait()
	after, _ := json.Marshal(snapshot)
	if string(before) != string(after) {
		t.Fatal("returned trace changed after freeze")
	}
}
