package verifier

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"syscall"
	"testing"
)

func TestNetworkDiagnosticCodeIsBoundedAndCredentialFree(t *testing.T) {
	tests := []struct {
		err  error
		want string
	}{
		{context.DeadlineExceeded, "timeout"},
		{fmt.Errorf("dial: %w", syscall.ECONNREFUSED), "connection_refused"},
		{fmt.Errorf("read: %w", syscall.ECONNRESET), "connection_reset"},
		{errors.New("SOCKS5 username/password authentication failed SECRET_CANARY"), "proxy_auth"},
		{errors.New("unclassified SECRET_CANARY"), "network_other"},
	}
	for _, test := range tests {
		if got := networkDiagnosticCode(test.err); got != test.want {
			t.Fatalf("code=%q want=%q err=%T", got, test.want, test.err)
		}
	}
	result := classifyNetError("init", errors.New("SECRET_CANARY"))
	if result.DiagnosticCode != "network_other" || result.Detail != "网络或协议阶段失败（诊断码：network_other）" {
		t.Fatalf("unexpected safe result: %+v", result)
	}
}

func TestDeviceDiagnosticCodeIsBoundedAndCredentialFree(t *testing.T) {
	tests := []struct {
		err  error
		want string
	}{
		{&Error{Stage: "websocket", Err: syscall.ECONNREFUSED}, "device_websocket_connection_refused"},
		{&Error{Stage: "http", HTTP: http.StatusTooManyRequests}, "device_http_429"},
		{&Error{Stage: "provisioning", Code: -1}, "device_provisioning_business"},
		{fmt.Errorf("dial: %w", context.DeadlineExceeded), "device_registration_timeout"},
		{errors.New("SECRET_CANARY"), "device_registration_failed"},
	}
	for _, test := range tests {
		if got := DeviceDiagnosticCode(test.err); got != test.want || strings.Contains(got, "SECRET_CANARY") {
			t.Fatalf("code=%q want=%q", got, test.want)
		}
	}
}
