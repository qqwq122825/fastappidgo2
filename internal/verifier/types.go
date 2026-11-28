// Package verifier implements persistent Anisette v3 devices and Apple's GSA
// SRP authentication protocol entirely in Go.
package verifier

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"

	"concurrentgo/internal/proxyfetch"
	xproxy "golang.org/x/net/proxy"
)

const (
	DefaultOrigin    = "https://new.ani.sidestore.io"
	defaultGSAURL    = "https://gsa.apple.com/grandslam/GsService2"
	defaultLookupURL = "https://gsa.apple.com/grandslam/GsService2/lookup"
	maxBody          = 1 << 20
)

//go:embed apple-root-ca.pem
var appleRootPEM []byte

type Config struct {
	Root          string
	Origin        string
	Capacity      int
	MaxUses       int
	HeaderMaxUses int
	HeaderTTL     time.Duration
	Timeout       time.Duration
	GSAURL        string
	LookupURL     string
	Mock          bool
}

type Result struct {
	Status           string
	Kind             string
	Stage            string
	Detail           string
	DiagnosticCode   string
	HTTP             int
	AppleEC          *int
	Latency          time.Duration
	Attempts         int
	PasswordVerified bool
}

type Identity map[string]string

type Error struct {
	Stage string
	HTTP  int
	Code  int
	Err   error
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.HTTP != 0 {
		return fmt.Sprintf("设备协议阶段 %s 返回 HTTP %d", e.Stage, e.HTTP)
	}
	if e.Code != 0 {
		return fmt.Sprintf("设备协议阶段 %s 返回业务码 %d", e.Stage, e.Code)
	}
	return "设备协议阶段 " + e.Stage + " 失败"
}
func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func normalizedConfig(cfg Config) Config {
	if cfg.Origin == "" {
		cfg.Origin = DefaultOrigin
	}
	if cfg.Capacity < 1 {
		cfg.Capacity = 1
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Second
	}
	if cfg.HeaderMaxUses <= 0 {
		cfg.HeaderMaxUses = 100
	}
	if cfg.HeaderTTL <= 0 {
		cfg.HeaderTTL = 5 * time.Minute
	}
	if cfg.GSAURL == "" {
		cfg.GSAURL = defaultGSAURL
	}
	if cfg.LookupURL == "" {
		cfg.LookupURL = defaultLookupURL
	}
	return cfg
}

func rootPool() *x509.CertPool {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	pool.AppendCertsFromPEM(appleRootPEM)
	return pool
}

func newTransport(endpoint *proxyfetch.Endpoint) (*http.Transport, error) {
	dialer := (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	if endpoint != nil {
		var auth *xproxy.Auth
		if endpoint.Username != "" || endpoint.Password != "" {
			auth = &xproxy.Auth{User: endpoint.Username, Password: endpoint.Password}
		}
		forward := &contextDialer{dialer: net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}}
		socks, err := xproxy.SOCKS5("tcp", endpoint.SafeAddress(), auth, forward)
		if err != nil {
			return nil, &Error{Stage: "proxy", Err: err}
		}
		ctxDialer, ok := socks.(xproxy.ContextDialer)
		if !ok {
			return nil, &Error{Stage: "proxy_context"}
		}
		dialer = ctxDialer.DialContext
	}
	return &http.Transport{
		Proxy: nil, DialContext: dialer,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: rootPool()},
		TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 20 * time.Second,
		IdleConnTimeout: 30 * time.Second, MaxIdleConns: 128, MaxIdleConnsPerHost: 16,
		ForceAttemptHTTP2: true, MaxResponseHeaderBytes: 64 << 10,
	}, nil
}

type contextDialer struct{ dialer net.Dialer }

func (d *contextDialer) Dial(network, address string) (net.Conn, error) {
	return d.dialer.Dial(network, address)
}
func (d *contextDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return d.dialer.DialContext(ctx, network, address)
}

func newHTTPClient(endpoint *proxyfetch.Endpoint, timeout time.Duration) (*http.Client, *http.Transport, error) {
	transport, err := newTransport(endpoint)
	if err != nil {
		return nil, nil, err
	}
	return &http.Client{Transport: transport, Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, transport, nil
}

func classifyNetError(stage string, err error) Result {
	kind := "network"
	code := networkDiagnosticCode(err)
	if errors.Is(err, context.Canceled) {
		kind = "canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		kind = "timeout"
	}
	lower := strings.ToLower(fmt.Sprintf("%T", err))
	if strings.Contains(lower, "tls") || strings.Contains(lower, "certificate") {
		kind = "tls"
	}
	if strings.HasPrefix(code, "tls_") {
		kind = "tls"
	}
	return Result{Status: "error", Kind: kind, Stage: stage, Detail: "网络或协议阶段失败（诊断码：" + code + "）", DiagnosticCode: code}
}

// networkDiagnosticCode deliberately returns a bounded, credential-free code.
// It never persists raw network errors, proxy addresses, usernames or passwords.
func networkDiagnosticCode(err error) string {
	switch {
	case err == nil:
		return "none"
	case errors.Is(err, context.Canceled):
		return "context_canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, syscall.EMFILE), errors.Is(err, syscall.ENFILE):
		return "fd_exhausted"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection_refused"
	case errors.Is(err, syscall.ECONNRESET):
		return "connection_reset"
	case errors.Is(err, syscall.EPIPE):
		return "broken_pipe"
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH):
		return "network_unreachable"
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "unexpected_eof"
	case errors.Is(err, io.EOF):
		return "eof"
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "dns_failure"
	}
	var unknownAuthority x509.UnknownAuthorityError
	var certificateInvalid x509.CertificateInvalidError
	var hostnameInvalid x509.HostnameError
	if errors.As(err, &unknownAuthority) || errors.As(err, &certificateInvalid) || errors.As(err, &hostnameInvalid) {
		return "tls_certificate"
	}
	var recordHeader tls.RecordHeaderError
	if errors.As(err, &recordHeader) {
		return "tls_protocol"
	}
	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "authentication failed"), strings.Contains(lower, "username/password"):
		return "proxy_auth"
	case strings.Contains(lower, "socks"), strings.Contains(lower, "proxyconnect"):
		return "proxy_connect"
	case strings.Contains(lower, "no such host"), strings.Contains(lower, "server misbehaving"):
		return "dns_failure"
	case strings.Contains(lower, "tls"), strings.Contains(lower, "certificate"):
		return "tls_failure"
	case strings.Contains(lower, "timeout"):
		return "timeout"
	case strings.Contains(lower, "connection closed"), strings.Contains(lower, "closed network connection"):
		return "connection_closed"
	default:
		return "network_other"
	}
}

// DeviceDiagnosticCode reduces device provisioning failures to a bounded,
// credential-free stage/category. It deliberately excludes raw URLs, proxy
// endpoints, websocket payloads and upstream error strings.
func DeviceDiagnosticCode(err error) string {
	if err == nil {
		return "device_registration_failed"
	}
	var deviceErr *Error
	if errors.As(err, &deviceErr) {
		stage := deviceDiagnosticStage(deviceErr.Stage)
		prefix := "device_" + stage
		if stage == "http" {
			prefix = "device"
		}
		switch {
		case deviceErr.HTTP == http.StatusTooManyRequests:
			return prefix + "_http_429"
		case deviceErr.HTTP >= 500 && deviceErr.HTTP <= 599:
			return prefix + "_http_5xx"
		case deviceErr.HTTP >= 400 && deviceErr.HTTP <= 499:
			return prefix + "_http_4xx"
		case deviceErr.HTTP != 0:
			return prefix + "_http_other"
		case deviceErr.Code != 0:
			return prefix + "_business"
		case deviceErr.Err != nil:
			return prefix + "_" + networkDiagnosticCode(deviceErr.Err)
		default:
			return prefix
		}
	}
	code := networkDiagnosticCode(err)
	if code == "network_other" {
		return "device_registration_failed"
	}
	return "device_registration_" + code
}

func deviceDiagnosticStage(stage string) string {
	switch stage {
	case "http", "client_info_format", "lookup_format", "websocket", "provisioning_receive", "provisioning_message", "provisioning_send", "provisioning_format", "provisioning", "provisioning_incomplete", "invalid_state", "get_headers_format", "proxy", "proxy_context":
		return stage
	default:
		return "registration"
	}
}
