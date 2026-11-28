package proxyfetch

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"syscall"
	"time"
)

// TransportTrace describes only this process's visible stream. Even an EOF
// before local cleanup does not identify a physical proxy/server: a VPN, tunnel
// or other intermediary may be the immediate stream peer. No payload, host,
// credentials, target URL or raw error text is retained.
type TransportTrace struct {
	ContextError        string          `json:"context_error"`
	DeadlineKnown       bool            `json:"deadline_known"`
	DeadlineRemainingMS float64         `json:"deadline_remaining_ms"`
	Phase               string          `json:"phase"`
	ResultErrorCode     string          `json:"result_error_code,omitempty"`
	FirstError          *TransportError `json:"first_error,omitempty"`
	Connections         []SocketTrace   `json:"connections"`
}

type TransportError struct {
	Sequence                         uint64  `json:"sequence"`
	Operation                        string  `json:"operation"`
	Phase                            string  `json:"phase"`
	Kind                             string  `json:"kind"`
	AtMS                             float64 `json:"at_ms"`
	ContextError                     string  `json:"context_error"`
	DeadlineKnown                    bool    `json:"deadline_known"`
	DeadlineRemainingMS              float64 `json:"deadline_remaining_ms"`
	LocalCloseBeforeError            bool    `json:"local_close_before_error"`
	SocketDeadlineExpiredBeforeError bool    `json:"socket_deadline_expired_before_error"`
}

type TransportEvent struct {
	Sequence  uint64  `json:"sequence"`
	AtMS      float64 `json:"at_ms"`
	Phase     string  `json:"phase"`
	Operation string  `json:"operation,omitempty"`
	Kind      string  `json:"kind,omitempty"`
}

type SocketTrace struct {
	MethodReplyBytes     int              `json:"method_reply_bytes"`
	AuthReplyBytes       int              `json:"auth_reply_bytes"`
	ConnectReplyBytes    int              `json:"connect_reply_bytes"`
	BoundAddressBytes    int              `json:"bound_address_bytes"`
	ConnectReserved      uint8            `json:"connect_reserved"`
	ID                   int              `json:"id"`
	Phase                string           `json:"phase"`
	GreetingValid        bool             `json:"greeting_valid"`
	MethodReplyReceived  bool             `json:"method_reply_received"`
	MethodVersion        uint8            `json:"method_version"`
	SelectedMethod       uint8            `json:"selected_method"`
	AuthReplyReceived    bool             `json:"auth_reply_received"`
	AuthVersion          uint8            `json:"auth_version"`
	AuthStatus           uint8            `json:"auth_status"`
	ConnectRequestValid  bool             `json:"connect_request_valid"`
	ConnectReplyReceived bool             `json:"connect_reply_received"`
	ConnectVersion       uint8            `json:"connect_version"`
	ConnectReplyCode     uint8            `json:"connect_reply_code"`
	BoundAddressType     uint8            `json:"bound_address_type"`
	BoundAddressComplete bool             `json:"bound_address_complete"`
	LocalCloseObserved   bool             `json:"local_close_observed"`
	LocalCloseSequence   uint64           `json:"local_close_sequence"`
	LocalCloseAtMS       float64          `json:"local_close_at_ms"`
	FirstError           *TransportError  `json:"first_error,omitempty"`
	Events               []TransportEvent `json:"events"`
}

type socketTraceState struct {
	value             SocketTrace
	state             string
	count             int
	needed            int
	version           byte
	command           byte
	reserved          byte
	atyp              byte
	valid             bool
	authUserRemaining int
	authPassRemaining int
	readDeadline      time.Time
	writeDeadline     time.Time
}

type transportCollector struct {
	mu         sync.Mutex
	ctx        context.Context // Original Visit context, not http.Transport's WithoutCancel dial context.
	started    time.Time
	frozen     bool
	completed  bool
	sequence   uint64
	phase      string
	firstError *TransportError
	sockets    []*socketTraceState
}

func newTransportCollector(ctx context.Context, started time.Time) *transportCollector {
	return &transportCollector{ctx: ctx, started: started, phase: "proxy_dial"}
}
func (t *transportCollector) nextLocked() uint64 { t.sequence++; return t.sequence }
func (t *transportCollector) eventLocked(s *socketTraceState, operation, kind string) uint64 {
	seq := t.nextLocked()
	if len(s.value.Events) < 24 {
		s.value.Events = append(s.value.Events, TransportEvent{Sequence: seq, AtMS: milliseconds(time.Since(t.started)), Phase: s.value.Phase, Operation: operation, Kind: kind})
	}
	return seq
}
func (t *transportCollector) phaseLocked(s *socketTraceState, phase string) {
	t.phase = phase
	if s.value.Phase != phase {
		s.value.Phase = phase
		t.eventLocked(s, "", "")
	}
}
func (t *transportCollector) beginDial() *socketTraceState {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	s := &socketTraceState{value: SocketTrace{ID: len(t.sockets) + 1, Phase: "proxy_dial"}, state: "greeting_write", valid: true}
	if !t.frozen && len(t.sockets) < 8 {
		t.sockets = append(t.sockets, s)
		t.phase = "proxy_dial"
		t.eventLocked(s, "dial", "start")
	}
	return s
}
func (t *transportCollector) dialDone(s *socketTraceState, err error) {
	if t == nil || s == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.frozen {
		return
	}
	if err != nil {
		t.errorLocked(s, "dial", err)
		return
	}
	t.phaseLocked(s, "socks_method_reply")
}
func (t *transportCollector) setPhase(phase string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.frozen || t.completed {
		return
	}
	if len(t.sockets) > 0 {
		t.phaseLocked(t.sockets[len(t.sockets)-1], phase)
	} else {
		t.phase = phase
	}
}
func (t *transportCollector) complete() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.frozen {
		return
	}
	t.completed = true
	t.phase = "complete"
	if len(t.sockets) > 0 {
		t.phaseLocked(t.sockets[len(t.sockets)-1], "complete")
	}
}
func safeIOErrorKind(err error) string {
	switch {
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "unexpected_eof"
	case errors.Is(err, io.EOF):
		return "eof"
	case errors.Is(err, syscall.ECONNRESET):
		return "connection_reset"
	case errors.Is(err, syscall.EPIPE):
		return "broken_pipe"
	case errors.Is(err, net.ErrClosed), errors.Is(err, io.ErrClosedPipe):
		return "closed"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}
	var nerr net.Error
	if errors.As(err, &nerr) && nerr.Timeout() {
		return "timeout"
	}
	return "io_error"
}
func (t *transportCollector) errorLocked(s *socketTraceState, operation string, err error) {
	if t.completed || t.frozen || err == nil {
		return
	}
	now := time.Now()
	entry := &TransportError{Operation: operation, Phase: s.value.Phase, Kind: safeIOErrorKind(err), AtMS: milliseconds(now.Sub(t.started)), LocalCloseBeforeError: s.value.LocalCloseObserved}
	if t.ctx.Err() != nil {
		if errors.Is(t.ctx.Err(), context.Canceled) {
			entry.ContextError = "canceled"
		} else if errors.Is(t.ctx.Err(), context.DeadlineExceeded) {
			entry.ContextError = "deadline_exceeded"
		} else {
			entry.ContextError = "context_error"
		}
	}
	if deadline, ok := t.ctx.Deadline(); ok {
		entry.DeadlineKnown = true
		entry.DeadlineRemainingMS = milliseconds(deadline.Sub(now))
	}
	deadline := s.readDeadline
	if operation == "write" {
		deadline = s.writeDeadline
	}
	entry.SocketDeadlineExpiredBeforeError = !deadline.IsZero() && !now.Before(deadline)
	entry.Sequence = t.eventLocked(s, operation, entry.Kind)
	if s.value.FirstError == nil {
		s.value.FirstError = entry
	}
	if t.firstError == nil {
		t.firstError = entry
	}
}
func (t *transportCollector) finish(err error) *TransportTrace {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.frozen = true
	result := &TransportTrace{Phase: t.phase, ResultErrorCode: ErrorCode(err), Connections: make([]SocketTrace, 0, len(t.sockets))}
	if t.ctx.Err() != nil {
		if errors.Is(t.ctx.Err(), context.Canceled) {
			result.ContextError = "canceled"
		} else if errors.Is(t.ctx.Err(), context.DeadlineExceeded) {
			result.ContextError = "deadline_exceeded"
		}
	}
	if deadline, ok := t.ctx.Deadline(); ok {
		result.DeadlineKnown = true
		result.DeadlineRemainingMS = milliseconds(time.Until(deadline))
	}
	if err == nil {
		result.Phase = "complete"
	} else if t.firstError != nil {
		copy := *t.firstError
		result.FirstError = &copy
	}
	for _, state := range t.sockets {
		value := state.value
		value.Events = append([]TransportEvent(nil), value.Events...)
		if value.FirstError != nil {
			copy := *value.FirstError
			value.FirstError = &copy
		}
		if err == nil {
			value.FirstError = nil
		}
		result.Connections = append(result.Connections, value)
	}
	return result
}

// tracedConn forwards every operation unchanged. It inspects only the public
// SOCKS framing scalars necessary to follow state; auth and address bytes are
// skipped immediately without retaining their values. Partial reads/writes are
// counted by the bytes actually transferred, not by caller buffer capacity.
type tracedConn struct {
	net.Conn
	collector *transportCollector
	state     *socketTraceState
}

func (c *tracedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.collector.mu.Lock()
	defer c.collector.mu.Unlock()
	if !c.collector.frozen {
		c.consumeReadLocked(p[:n])
		if err != nil {
			c.collector.errorLocked(c.state, "read", err)
		}
	}
	return n, err
}
func (c *tracedConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.collector.mu.Lock()
	defer c.collector.mu.Unlock()
	if !c.collector.frozen {
		c.consumeWriteLocked(p[:n])
		if err != nil {
			c.collector.errorLocked(c.state, "write", err)
		}
	}
	return n, err
}
func (c *tracedConn) Close() error {
	c.collector.mu.Lock()
	if !c.collector.frozen && !c.state.value.LocalCloseObserved {
		c.state.value.LocalCloseObserved = true
		c.state.value.LocalCloseAtMS = milliseconds(time.Since(c.collector.started))
		c.state.value.LocalCloseSequence = c.collector.eventLocked(c.state, "close", "local")
	}
	c.collector.mu.Unlock()
	return c.Conn.Close()
}
func (c *tracedConn) SetDeadline(deadline time.Time) error {
	c.collector.mu.Lock()
	defer c.collector.mu.Unlock()
	err := c.Conn.SetDeadline(deadline)
	if err == nil && !c.collector.frozen {
		c.state.readDeadline = deadline
		c.state.writeDeadline = deadline
	}
	return err
}
func (c *tracedConn) SetReadDeadline(deadline time.Time) error {
	c.collector.mu.Lock()
	defer c.collector.mu.Unlock()
	err := c.Conn.SetReadDeadline(deadline)
	if err == nil && !c.collector.frozen {
		c.state.readDeadline = deadline
	}
	return err
}
func (c *tracedConn) SetWriteDeadline(deadline time.Time) error {
	c.collector.mu.Lock()
	defer c.collector.mu.Unlock()
	err := c.Conn.SetWriteDeadline(deadline)
	if err == nil && !c.collector.frozen {
		c.state.writeDeadline = deadline
	}
	return err
}

func (c *tracedConn) consumeWriteLocked(p []byte) {
	s := c.state
	t := c.collector
	if s.state == "stream" || s.state == "invalid" {
		return
	}
	for _, b := range p {
		switch s.state {
		case "greeting_write":
			if s.count == 0 {
				s.version = b
			}
			if s.count == 1 {
				s.needed = 2 + int(b)
				s.valid = s.version == 5 && b > 0
			}
			s.count++
			if s.needed > 0 && s.count >= s.needed {
				s.value.GreetingValid = s.valid
				s.state = "method_read"
				s.count = 0
				t.phaseLocked(s, "socks_method_reply")
			}
		case "auth_write_version":
			s.state = "auth_write_user_length"
		case "auth_write_user_length":
			s.authUserRemaining = int(b)
			if s.authUserRemaining == 0 {
				s.state = "auth_write_password_length"
			} else {
				s.state = "auth_write_user"
			}
		case "auth_write_user":
			s.authUserRemaining--
			if s.authUserRemaining == 0 {
				s.state = "auth_write_password_length"
			}
		case "auth_write_password_length":
			s.authPassRemaining = int(b)
			if s.authPassRemaining == 0 {
				s.state = "auth_read"
				s.count = 0
				t.phaseLocked(s, "socks_auth_reply")
			} else {
				s.state = "auth_write_password"
			}
		case "auth_write_password":
			s.authPassRemaining--
			if s.authPassRemaining == 0 {
				s.state = "auth_read"
				s.count = 0
				t.phaseLocked(s, "socks_auth_reply")
			}
		case "connect_write":
			switch s.count {
			case 0:
				s.version = b
			case 1:
				s.command = b
			case 2:
				s.reserved = b
			case 3:
				s.atyp = b
				switch b {
				case 1:
					s.needed = 10
				case 4:
					s.needed = 22
				case 3:
					s.needed = 0
				default:
					s.valid = false
				}
			case 4:
				if s.atyp == 3 {
					s.needed = 7 + int(b)
					if b == 0 {
						s.valid = false
					}
				}
			}
			s.count++
			if s.needed > 0 && s.count >= s.needed {
				s.value.ConnectRequestValid = s.valid && s.version == 5 && s.command == 1 && s.reserved == 0
				s.state = "connect_read"
				s.count = 0
				t.phaseLocked(s, "socks_connect_reply")
			}
		}
	}
}
func (c *tracedConn) consumeReadLocked(p []byte) {
	s := c.state
	t := c.collector
	if s.state == "stream" || s.state == "invalid" {
		return
	}
	for _, b := range p {
		switch s.state {
		case "method_read":
			s.value.MethodReplyBytes++
			if s.count == 0 {
				s.value.MethodVersion = b
			}
			s.count++
			if s.count == 2 {
				s.value.MethodReplyReceived = true
				s.value.SelectedMethod = b
				s.count = 0
				if s.value.MethodVersion == 5 && b == 0 {
					s.state = "connect_write"
					s.needed = 0
					s.valid = true
					t.phaseLocked(s, "socks_connect_reply")
				} else if s.value.MethodVersion == 5 && b == 2 {
					s.state = "auth_write_version"
					t.phaseLocked(s, "socks_auth_reply")
				} else {
					s.state = "invalid"
				}
			}
		case "auth_read":
			s.value.AuthReplyBytes++
			if s.count == 0 {
				s.value.AuthVersion = b
			}
			s.count++
			if s.count == 2 {
				s.value.AuthReplyReceived = true
				s.value.AuthStatus = b
				s.count = 0
				if s.value.AuthVersion == 1 && b == 0 {
					s.state = "connect_write"
					s.needed = 0
					s.valid = true
					t.phaseLocked(s, "socks_connect_reply")
				} else {
					s.state = "invalid"
				}
			}
		case "connect_read":
			s.value.ConnectReplyBytes++
			switch s.count {
			case 0:
				s.value.ConnectVersion = b
			case 1:
				s.value.ConnectReplyCode = b
			case 2:
				s.value.ConnectReserved = b
			case 3:
				s.value.BoundAddressType = b
			}
			s.count++
			if s.count == 4 {
				s.value.ConnectReplyReceived = true
				s.count = 0
				if s.value.ConnectVersion != 5 || s.value.ConnectReplyCode != 0 || s.value.ConnectReserved != 0 {
					s.state = "invalid"
					continue
				}
				switch s.value.BoundAddressType {
				case 1:
					s.needed = 6
					s.state = "bound_read"
				case 4:
					s.needed = 18
					s.state = "bound_read"
				case 3:
					s.state = "bound_length"
				default:
					s.state = "invalid"
				}
				if s.state != "invalid" {
					t.phaseLocked(s, "socks_connect_bound_addr")
				}
			}
		case "bound_length":
			s.needed = int(b) + 2
			s.count = 0
			s.state = "bound_read"
		case "bound_read":
			s.value.BoundAddressBytes++
			s.count++
			if s.count >= s.needed {
				s.value.BoundAddressComplete = true
				s.state = "stream"
				s.count = 0
			}
		}
	}
}
