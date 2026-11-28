package proxyfetch

import (
	"sync"
	"time"
)

// Timing contains measured network-stage milliseconds for one VisitDetailed.
// Redirects are followed on the same proxy and each stage is accumulated across
// all hops. ConnectMS includes TCP dial and the complete SOCKS5 handshake, not
// only reaching the proxy TCP port. ProxyDialMS measures TCP dial to the proxy
// (including proxy-host DNS if needed). SocksHandshakeMS is ConnectMS minus
// ProxyDialMS, including SOCKS negotiation and proxy-side target DNS/connect.
// These are cumulative across redirects. TLSMS measures TLS handshake callbacks.
// TTFBMS sums WroteRequest -> GotFirstResponseByte intervals; if no first byte
// arrives for a hop, that incomplete interval is zero rather than a fabricated
// TTFB. HeadersMS measures entry -> final Do return with complete headers;
// it includes earlier redirect hops and any intermediate-body work net/http
// performs. BodyReadMS/BodyBytes count only explicit final body reads (zero in
// StatusOnly). TotalMS includes cleanup and, in SampleBody, the bounded final
// body read. Interrupted dial/TLS time is measured to exit.
type Timing struct {
	TransportTrace   *TransportTrace `json:"transport_trace,omitempty"`
	ConnectMS        float64         `json:"connect_ms"`
	ProxyDialMS      float64         `json:"proxy_dial_ms"`
	SocksHandshakeMS float64         `json:"socks_handshake_ms"`
	TLSMS            float64         `json:"tls_ms"`
	TTFBMS           float64         `json:"ttfb_ms"`
	TotalMS          float64         `json:"total_ms"`
	HeadersMS        float64         `json:"headers_ms"`
	BodyReadMS       float64         `json:"body_read_ms"`
	BodyBytes        int64           `json:"body_bytes"`
}

// httptrace callbacks may run on transport goroutines. Freeze before returning
// a value so late callbacks cannot race with callers serializing their result.
type timingRecorder struct {
	mu               sync.Mutex
	closed           bool
	connectStarted   time.Time
	proxyDialStarted time.Time
	tlsStarted       time.Time
	wrote            time.Time
	connectMS        float64
	proxyDialMS      float64
	tlsMS            float64
	ttfbMS           float64
	headersMS        float64
	bodyReadMS       float64
	bodyBytes        int64
}

func milliseconds(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func (r *timingRecorder) connectStart() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed {
		r.connectStarted = time.Now()
	}
}
func (r *timingRecorder) connectDone() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed && !r.connectStarted.IsZero() {
		r.connectMS += milliseconds(time.Since(r.connectStarted))
		r.connectStarted = time.Time{}
	}
}
func (r *timingRecorder) proxyDialStart() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed {
		r.proxyDialStarted = time.Now()
	}
}
func (r *timingRecorder) proxyDialDone() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed && !r.proxyDialStarted.IsZero() {
		r.proxyDialMS += milliseconds(time.Since(r.proxyDialStarted))
		r.proxyDialStarted = time.Time{}
	}
}

func (r *timingRecorder) tlsStart() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed {
		r.tlsStarted = time.Now()
	}
}
func (r *timingRecorder) tlsDone() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed && !r.tlsStarted.IsZero() {
		r.tlsMS += milliseconds(time.Since(r.tlsStarted))
		r.tlsStarted = time.Time{}
	}
}
func (r *timingRecorder) wroteRequest(success bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.wrote = time.Time{}
	if success {
		r.wrote = time.Now()
	}
}
func (r *timingRecorder) firstByte() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed && !r.wrote.IsZero() {
		r.ttfbMS += milliseconds(time.Since(r.wrote))
		r.wrote = time.Time{}
	}
}
func (r *timingRecorder) headers(elapsed time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed {
		r.headersMS = milliseconds(elapsed)
	}
}
func (r *timingRecorder) body(elapsed time.Duration, bytes int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed {
		r.bodyReadMS += milliseconds(elapsed)
		r.bodyBytes += bytes
	}
}

func (r *timingRecorder) finish(started time.Time) Timing {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.closed = true
	if !r.connectStarted.IsZero() {
		r.connectMS += milliseconds(now.Sub(r.connectStarted))
	}
	if !r.proxyDialStarted.IsZero() {
		r.proxyDialMS += milliseconds(now.Sub(r.proxyDialStarted))
	}
	if !r.tlsStarted.IsZero() {
		r.tlsMS += milliseconds(now.Sub(r.tlsStarted))
	}
	return Timing{ConnectMS: r.connectMS, ProxyDialMS: r.proxyDialMS, SocksHandshakeMS: max(r.connectMS-r.proxyDialMS, 0), TLSMS: r.tlsMS, TTFBMS: r.ttfbMS, TotalMS: milliseconds(now.Sub(started)), HeadersMS: r.headersMS, BodyReadMS: r.bodyReadMS, BodyBytes: r.bodyBytes}
}
