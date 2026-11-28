// Package proxyfetch obtains SOCKS5 endpoints and performs HTTP requests through
// those endpoints. It never falls back to a direct target connection.
package proxyfetch

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/net/proxy"
)

const maxProviderBytes = 1 << 20

// Endpoint holds private proxy credentials. Do not serialize an Endpoint into
// API responses or logs: use SafeAddress instead.
type Endpoint struct {
	Host     string
	Port     int
	Username string
	Password string
}

func (e Endpoint) SafeAddress() string { return net.JoinHostPort(e.Host, strconv.Itoa(e.Port)) }

// Error deliberately contains no upstream URL, credentials, or response body.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

func ErrorCode(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	if err == nil {
		return ""
	}
	return "internal"
}

func safeError(code, message string) error { return &Error{Code: code, Message: message} }

// The provider transport is shared to reuse provider API connections, but never
// inherits HTTP_PROXY/HTTPS_PROXY environment settings. Worker limits in the
// scheduler bound the number of simultaneous requests.
var providerTransport = &http.Transport{
	Proxy:                  nil,
	DialContext:            (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
	TLSHandshakeTimeout:    10 * time.Second,
	ResponseHeaderTimeout:  15 * time.Second,
	IdleConnTimeout:        30 * time.Second,
	MaxIdleConns:           2048,
	MaxIdleConnsPerHost:    256,
	ForceAttemptHTTP2:      true,
	MaxResponseHeaderBytes: 64 << 10,
}
var providerClient = &http.Client{
	Transport: providerTransport,
	Timeout:   30 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("provider redirect limit")
		}
		if via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
			return errors.New("provider insecure redirect")
		}
		if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
			return errors.New("provider invalid redirect")
		}
		return nil
	},
}

// Fetch accepts either a direct socks5[h] URL or an HTTP(S) proxy-provider API.
// Provider text and common JSON containers are accepted; only the first proxy
// record is used. A new Fetch call is made by the scheduler for every retry.
func Fetch(ctx context.Context, apiURL string) (Endpoint, error) {
	endpoints, err := FetchBatch(ctx, apiURL, 1)
	if err != nil {
		return Endpoint{}, err
	}
	return endpoints[0], nil
}

// FetchBatch requests up to limit endpoints, capped at 1000. An existing num
// query parameter is adjusted; endpoints that use a different API contract are
// left untouched. Batch callers must consume each result rather than discarding
// the unused records of a paid provider response.
func FetchBatch(ctx context.Context, apiURL string, limit int) ([]Endpoint, error) {
	if ctx.Err() != nil {
		return nil, classify(ctx, ctx.Err(), "proxy_fetch", "获取代理失败")
	}
	if limit < 1 {
		return nil, safeError("proxy_parse", "代理批量大小必须大于 0")
	}
	if limit > 1000 {
		limit = 1000
	}
	raw := strings.TrimSpace(apiURL)
	u, err := url.Parse(raw)
	if err != nil {
		return nil, safeError("proxy_parse", "代理接口地址格式错误")
	}
	if u.Scheme == "socks5" || u.Scheme == "socks5h" {
		ep, err := parseEndpoint(raw)
		if err != nil {
			return nil, err
		}
		return []Endpoint{ep}, nil
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.Fragment != "" {
		return nil, safeError("proxy_parse", "代理接口必须是 HTTP(S) 地址或 SOCKS5 地址")
	}
	query := u.Query()
	if query.Has("num") {
		query.Set("num", strconv.Itoa(limit))
		u.RawQuery = query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, safeError("proxy_parse", "无法创建代理接口请求")
	}
	req.Header.Set("Accept", "application/json, text/plain;q=0.9")
	resp, err := providerClient.Do(req)
	if err != nil {
		return nil, classify(ctx, err, "proxy_fetch", "获取代理失败")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, safeError("proxy_fetch", fmt.Sprintf("代理接口返回 HTTP %d", resp.StatusCode))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProviderBytes+1))
	if err != nil {
		return nil, classify(ctx, err, "proxy_fetch", "读取代理接口响应失败")
	}
	if len(body) > maxProviderBytes {
		return nil, safeError("proxy_parse", "代理接口响应超过 1 MiB")
	}
	return ParseBatch(body, limit)
}

// ParseBatch handles plain newline-delimited records and JSON arrays/containers.
func ParseBatch(body []byte, limit int) ([]Endpoint, error) {
	if limit < 1 {
		return nil, safeError("proxy_parse", "代理批量大小必须大于 0")
	}
	if limit > 1000 {
		limit = 1000
	}
	value := strings.TrimSpace(string(body))
	if value == "" {
		return nil, safeError("proxy_parse", "代理接口返回空内容")
	}
	if isJSON(value) {
		var decoded any
		dec := json.NewDecoder(strings.NewReader(value))
		dec.UseNumber()
		if err := dec.Decode(&decoded); err != nil {
			return nil, safeError("proxy_parse", "代理接口 JSON 格式错误")
		}
		if err := dec.Decode(new(any)); err != io.EOF {
			return nil, safeError("proxy_parse", "代理接口包含多余内容")
		}
		return parseBatchValue(decoded, limit, 0)
	}
	endpoints := make([]Endpoint, 0, min(limit, 100))
	for _, line := range strings.Split(value, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		ep, err := parseEndpoint(line)
		if err != nil {
			return nil, err
		}
		endpoints = append(endpoints, ep)
		if len(endpoints) >= limit {
			break
		}
	}
	if len(endpoints) == 0 {
		return nil, safeError("proxy_parse", "代理接口没有返回可用地址")
	}
	return endpoints, nil
}

func parseBatchValue(value any, limit, depth int) ([]Endpoint, error) {
	if depth > 8 {
		return nil, safeError("proxy_parse", "代理接口 JSON 嵌套过深")
	}
	switch v := value.(type) {
	case string:
		return ParseBatch([]byte(v), limit)
	case []any:
		result := make([]Endpoint, 0, min(limit, len(v)))
		for _, record := range v {
			batch, err := parseBatchValue(record, limit-len(result), depth+1)
			if err != nil {
				return nil, err
			}
			result = append(result, batch...)
			if len(result) >= limit {
				break
			}
		}
		if len(result) > 0 {
			return result, nil
		}
	case map[string]any:
		if field(v, "host", "ip", "server", "hostname") != "" && field(v, "port", "proxy_port") != "" {
			ep, err := parseValue(v, depth+1)
			if err != nil {
				return nil, err
			}
			return []Endpoint{ep}, nil
		}
		for _, key := range []string{"data", "proxy", "proxies", "list", "result"} {
			if child, ok := v[key]; ok {
				return parseBatchValue(child, limit, depth+1)
			}
		}
	}
	return nil, safeError("proxy_parse", "无法识别代理接口格式，需要 host:port 或包含 ip/port 的 JSON")
}

// Parse parses an endpoint from provider bytes without exposing the input in an
// error. Supported JSON fields: ip/host/server, port, username/user, password/pass/pwd.
func Parse(body []byte) (Endpoint, error) {
	text := strings.TrimSpace(string(body))
	if text == "" {
		return Endpoint{}, safeError("proxy_parse", "代理接口返回空内容")
	}
	if isJSON(text) {
		var value any
		dec := json.NewDecoder(strings.NewReader(text))
		dec.UseNumber()
		if err := dec.Decode(&value); err != nil {
			return Endpoint{}, safeError("proxy_parse", "代理接口 JSON 格式错误")
		}
		if err := dec.Decode(new(any)); err != io.EOF {
			return Endpoint{}, safeError("proxy_parse", "代理接口包含多余内容")
		}
		return parseValue(value, 0)
	}
	// Many providers return one address per line. Do not concatenate records.
	for _, line := range strings.Split(text, "\n") {
		if s := strings.TrimSpace(line); s != "" {
			return parseEndpoint(s)
		}
	}
	return Endpoint{}, safeError("proxy_parse", "代理接口没有返回可用地址")
}

func isJSON(value string) bool {
	if strings.HasPrefix(value, "{") || strings.HasPrefix(value, "\"") {
		return true
	}
	if strings.HasPrefix(value, "[") {
		// A bracketed IPv6 endpoint is plain text, not a JSON array.
		if _, _, err := net.SplitHostPort(value); err == nil {
			return false
		}
		return true
	}
	return false
}

func parseValue(value any, depth int) (Endpoint, error) {
	if depth > 8 {
		return Endpoint{}, safeError("proxy_parse", "代理接口 JSON 嵌套过深")
	}
	switch v := value.(type) {
	case string:
		return Parse([]byte(v))
	case []any:
		if len(v) > 0 {
			return parseValue(v[0], depth+1)
		}
	case map[string]any:
		host := field(v, "host", "ip", "server", "hostname")
		port := field(v, "port", "proxy_port")
		if host != "" && port != "" {
			p, err := strconv.Atoi(port)
			if err != nil {
				return Endpoint{}, safeError("proxy_parse", "代理端口无效")
			}
			ep := Endpoint{Host: host, Port: p, Username: field(v, "username", "user", "user_name"), Password: field(v, "password", "pass", "pwd")}
			return validate(ep)
		}
		for _, key := range []string{"data", "proxy", "proxies", "list", "result"} {
			if child, ok := v[key]; ok {
				return parseValue(child, depth+1)
			}
		}
	}
	return Endpoint{}, safeError("proxy_parse", "无法识别代理接口格式，需要 host:port 或包含 ip/port 的 JSON")
}

func field(v map[string]any, keys ...string) string {
	for _, k := range keys {
		switch x := v[k].(type) {
		case string:
			if x != "" {
				return x
			}
		case json.Number:
			return string(x)
		}
	}
	return ""
}

func parseEndpoint(raw string) (Endpoint, error) {
	var ep Endpoint
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "socks5" && u.Scheme != "socks5h") || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
			return Endpoint{}, safeError("proxy_parse", "SOCKS5 地址格式错误")
		}
		ep.Host = u.Hostname()
		ep.Port, _ = strconv.Atoi(u.Port())
		if u.User != nil {
			ep.Username = u.User.Username()
			ep.Password, _ = u.User.Password()
		}
	} else {
		host, port, err := net.SplitHostPort(raw)
		if err == nil {
			ep.Host = host
			ep.Port, _ = strconv.Atoi(port)
		} else {
			parts := strings.SplitN(raw, ":", 4)
			if len(parts) != 4 {
				return Endpoint{}, safeError("proxy_parse", "代理地址需要 host:port 或 host:port:user:pass")
			}
			ep.Host = parts[0]
			ep.Port, _ = strconv.Atoi(parts[1])
			ep.Username = parts[2]
			ep.Password = parts[3]
		}
	}
	return validate(ep)
}

func validate(ep Endpoint) (Endpoint, error) {
	if ep.Port < 1 || ep.Port > 65535 || ep.Host == "" || len(ep.Host) > 253 {
		return Endpoint{}, safeError("proxy_parse", "代理主机或端口无效")
	}
	if net.ParseIP(ep.Host) == nil {
		for _, c := range ep.Host {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-') {
				return Endpoint{}, safeError("proxy_parse", "代理主机名无效")
			}
		}
		if strings.HasPrefix(ep.Host, "-") || strings.HasSuffix(ep.Host, "-") || strings.Contains(ep.Host, "..") {
			return Endpoint{}, safeError("proxy_parse", "代理主机名无效")
		}
	}
	if len(ep.Username) > 255 || len(ep.Password) > 255 || (ep.Username == "" && ep.Password != "") {
		return Endpoint{}, safeError("proxy_parse", "代理认证信息无效")
	}
	return ep, nil
}

// Visit makes one GET through the supplied SOCKS5 endpoint. DNS for target names
// is performed by the SOCKS server. Each attempt owns a fresh transport, so a
// connection can never accidentally be reused with a different proxy identity.
// HTTPS certificates remain verified. HTTP redirects also stay on this transport.
func Visit(ctx context.Context, ep Endpoint, targetURL string, onStage func(string)) (int, error) {
	status, _, err := VisitDetailed(ctx, ep, targetURL, onStage)
	return status, err
}

// VisitDetailed is Visit with measured stage timings. Its error classification,
// certificate policy, proxy routing and cancellation behavior are identical.
func VisitDetailed(ctx context.Context, ep Endpoint, targetURL string, onStage func(string)) (int, Timing, error) {
	return VisitDetailedWithOptions(ctx, ep, targetURL, onStage, VisitOptions{ResponseMode: SampleBody})
}

// VisitDetailedWithOptions changes only the final response completion condition.
// Empty options mean StatusOnly. Redirects retain net/http's normal behavior:
// http.Client may itself read a small intermediate redirect body before the
// final response; StatusOnly does not explicitly read the final response body.
func VisitDetailedWithOptions(ctx context.Context, ep Endpoint, targetURL string, onStage func(string), options VisitOptions) (status int, timing Timing, err error) {
	started := time.Now()
	var measurements timingRecorder
	var diagnostics *transportCollector
	if options.NetworkDiagnostics {
		diagnostics = newTransportCollector(ctx, started)
	}
	defer func() { timing = measurements.finish(started); timing.TransportTrace = diagnostics.finish(err) }()
	mode := options.ResponseMode
	if mode == "" {
		mode = StatusOnly
	}
	if mode != StatusOnly && mode != SampleBody {
		return 0, Timing{}, safeError("target_options", "响应完成模式必须为 status_only 或 sample_body")
	}
	if _, err := validate(ep); err != nil {
		return 0, Timing{}, err
	}
	target, err := url.Parse(targetURL)
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Hostname() == "" || target.User != nil || target.Fragment != "" {
		return 0, Timing{}, safeError("target_url", "目标地址必须是无认证信息的 HTTP(S) 地址")
	}
	if ctx.Err() != nil {
		return 0, Timing{}, classify(ctx, ctx.Err(), "target_connect", "目标请求失败")
	}
	var auth *proxy.Auth
	if ep.Username != "" {
		auth = &proxy.Auth{User: ep.Username, Password: ep.Password}
	}
	forward := &measuredForwardDialer{dialer: net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}, measurements: &measurements, diagnostics: diagnostics}
	dialer, err := proxy.SOCKS5("tcp", ep.SafeAddress(), auth, forward)
	if err != nil {
		return 0, Timing{}, safeError("proxy_connect", "无法创建 SOCKS5 连接器")
	}
	contextDialer, ok := dialer.(proxy.ContextDialer)
	if !ok {
		return 0, Timing{}, safeError("proxy_connect", "SOCKS5 连接器不支持取消")
	}
	if onStage != nil {
		onStage("connecting")
	}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			measurements.connectStart()
			conn, err := contextDialer.DialContext(ctx, network, address)
			measurements.connectDone()
			if err != nil {
				return nil, classify(ctx, err, "proxy_connect", "SOCKS5 连接失败")
			}
			return conn, nil
		},
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:    10 * time.Second,
		ResponseHeaderTimeout:  20 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
		DisableKeepAlives:      true,
		// Keep HTTP/1.1 isolation per task; no shared proxy-side multiplexed session.
		ForceAttemptHTTP2: false,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return safeError("target_redirect", "目标重定向超过 5 次")
		}
		if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
			return safeError("target_redirect", "目标重定向协议无效")
		}
		if req.URL.User != nil {
			return safeError("target_redirect", "目标重定向不能携带认证信息")
		}
		return nil
	}}
	trace := &httptrace.ClientTrace{
		TLSHandshakeStart: func() { diagnostics.setPhase("tls"); measurements.tlsStart() },
		TLSHandshakeDone:  func(tls.ConnectionState, error) { measurements.tlsDone() },
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			measurements.wroteRequest(info.Err == nil)
			if info.Err == nil {
				diagnostics.setPhase("awaiting_headers")
			}
		},
		GotFirstResponseByte: measurements.firstByte,
		GotConn: func(httptrace.GotConnInfo) {
			diagnostics.setPhase("http_write")
			if onStage != nil {
				onStage("requesting")
			}
		}}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodGet, target.String(), nil)
	if err != nil {
		return 0, Timing{}, safeError("target_url", "无法创建目标请求")
	}
	req.Header.Set("User-Agent", "ConcurrentGo/1.0 (+SOCKS5 connectivity check)")
	resp, err := client.Do(req)
	if resp != nil {
		measurements.headers(time.Since(started))
	}
	if err != nil {
		return 0, Timing{}, classify(ctx, err, "target_connect", "目标请求失败")
	}
	defer resp.Body.Close()
	if mode == StatusOnly {
		diagnostics.complete()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return resp.StatusCode, Timing{}, safeError("http_status", fmt.Sprintf("目标返回 HTTP %d", resp.StatusCode))
		}
		return resp.StatusCode, Timing{}, nil
	}
	// SampleBody intentionally preserves the legacy bounded body check. It is
	// opt-in in the options API, and body errors must not be hidden behind 200.
	diagnostics.setPhase("http_body")
	bodyStarted := time.Now()
	bytesRead, err := io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	measurements.body(time.Since(bodyStarted), bytesRead)
	if err != nil {
		return resp.StatusCode, Timing{}, classify(ctx, err, "target_read", "读取目标响应失败")
	}
	diagnostics.complete()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, Timing{}, safeError("http_status", fmt.Sprintf("目标返回 HTTP %d", resp.StatusCode))
	}
	return resp.StatusCode, Timing{}, nil
}

func classify(ctx context.Context, err error, fallback, message string) error {
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		return safeError("canceled", "请求已取消")
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return safeError("timeout", "请求超时")
	}
	var own *Error
	if errors.As(err, &own) {
		return own
	}
	var nerr net.Error
	if errors.As(err, &nerr) && nerr.Timeout() {
		return safeError("timeout", "请求超时")
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return safeError("connection_reset", "连接被重置（仅凭此错误无法确定故障链路）")
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return safeError("connection_closed", "连接提前关闭（仅凭此错误无法确定故障链路）")
	}
	var certErr *tls.CertificateVerificationError
	var unknownAuth x509.UnknownAuthorityError
	var invalidCert x509.CertificateInvalidError
	if errors.As(err, &certErr) || errors.As(err, &unknownAuth) || errors.As(err, &invalidCert) {
		return safeError("tls", "目标 TLS 证书验证失败")
	}
	// x/net wraps SOCKS authentication errors in net.OpError. Inspect only to
	// classify; never include its text (which can contain target/private addresses).
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "authentication") || strings.Contains(lower, "username/password") || strings.Contains(lower, "no acceptable authentication") {
		return safeError("proxy_auth", "SOCKS5 代理认证失败")
	}
	if strings.Contains(lower, "tls:") {
		return safeError("tls", "目标 TLS 握手失败")
	}
	return safeError(fallback, message)
}
