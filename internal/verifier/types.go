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
	"net"
	"net/http"
	"strings"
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
	return Result{Status: "error", Kind: kind, Stage: stage, Detail: "网络或协议阶段失败"}
}
