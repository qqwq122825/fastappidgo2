package proxyfetch

import (
	"context"
	"net"
)

// measuredForwardDialer measures only reaching the proxy TCP endpoint. DNS for
// a proxy hostname, if needed, is part of this dial. SOCKS negotiation and the
// proxy's target-side DNS/connect remain in the outer SOCKS connect duration.
// x/net/proxy uses DialContext because this type implements ContextDialer.
// No goroutine is introduced and the original net.Dialer policy is preserved.
type measuredForwardDialer struct {
	dialer       net.Dialer
	measurements *timingRecorder
	diagnostics  *transportCollector
}

func (d *measuredForwardDialer) Dial(network, address string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, address)
}
func (d *measuredForwardDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	d.measurements.proxyDialStart()
	state := d.diagnostics.beginDial()
	conn, err := d.dialer.DialContext(ctx, network, address)
	d.measurements.proxyDialDone()
	d.diagnostics.dialDone(state, err)
	if err == nil && d.diagnostics != nil {
		return &tracedConn{Conn: conn, collector: d.diagnostics, state: state}, nil
	}
	return conn, err
}
