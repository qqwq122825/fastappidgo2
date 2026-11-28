package verifier

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"concurrentgo/internal/proxyfetch"
	"github.com/coder/websocket"
	"howett.net/plist"
)

type Snapshot struct{ Available, Idle, Registered, InUse, Registering, Retired, RegisterErrors int }
type stateEnvelope struct {
	Schema int         `json:"schema"`
	Origin string      `json:"origin"`
	Uses   int         `json:"uses,omitempty"`
	State  deviceState `json:"state"`
}
type deviceProfile struct {
	Model      string `json:"model"`
	ClientInfo string `json:"client_info"`
	UserAgent  string `json:"user_agent"`
}
type deviceState struct {
	Identifier string        `json:"identifier"`
	ADIPB      *string       `json:"adi_pb"`
	Profile    deviceProfile `json:"profile"`
}

const localDeviceUserAgent = "akd/1.0 CFNetwork/902.2 Darwin/17.7.0"

var localDeviceModels = [...]string{
	"MacBookPro11,1", "MacBookPro11,2", "MacBookPro11,3", "MacBookPro11,4", "MacBookPro11,5",
	"MacBookPro12,1", "MacBookPro13,1", "MacBookPro13,2", "MacBookPro13,3",
	"MacBookPro14,1", "MacBookPro14,2", "MacBookPro14,3",
	"MacBookAir6,1", "MacBookAir6,2", "MacBookAir7,1", "MacBookAir7,2",
	"iMac14,1", "iMac14,2", "iMac14,3", "iMac14,4", "iMac15,1", "iMac16,1", "iMac16,2", "iMac17,1",
	"Macmini7,1", "MacPro6,1",
}

func localDeviceProfile(identifier []byte) deviceProfile {
	model := localDeviceModels[int(identifier[0])%len(localDeviceModels)]
	return deviceProfile{
		Model:      model,
		ClientInfo: fmt.Sprintf("<%s> <Mac OS X;10.13.6;17G65> <com.apple.AuthKit/1 (com.apple.akd/1.0)>", model),
		UserAgent:  localDeviceUserAgent,
	}
}

func (p deviceProfile) valid() bool {
	if strings.ContainsAny(p.Model+p.ClientInfo+p.UserAgent, "\r\n") || p.UserAgent != localDeviceUserAgent {
		return false
	}
	wanted := false
	for _, model := range localDeviceModels {
		if p.Model == model {
			wanted = true
			break
		}
	}
	return wanted && p.ClientInfo == fmt.Sprintf("<%s> <Mac OS X;10.13.6;17G65> <com.apple.AuthKit/1 (com.apple.akd/1.0)>", p.Model)
}

func (p deviceProfile) clientInfo() clientInfo {
	return clientInfo{ClientInfo: p.ClientInfo, UserAgent: p.UserAgent}
}

type device struct {
	slot, uses                  int
	inUse, registering, retired bool
	state                       deviceState
	identity                    Identity
	headerUses                  int
	headerExpiry                time.Time
	headerLoading               bool
}
type Pool struct {
	cfg                     Config
	key, base               string
	store                   *deviceStore
	mu                      sync.Mutex
	notify                  chan struct{}
	devices                 []*device
	registered, idle, inUse int
	registering             int
	registerErrors, retired int
}
type Lease struct {
	pool     *Pool
	dev      *device
	released bool
}

func NewPool(cfg Config) (*Pool, error) {
	cfg, key, base, err := deviceStorage(cfg)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(base, 0700); err != nil {
		return nil, err
	}
	_ = os.Chmod(cfg.Root, 0700)
	_ = os.Chmod(filepath.Dir(base), 0700)
	_ = os.Chmod(base, 0700)
	store, err := openDeviceStore(cfg)
	if err != nil {
		return nil, err
	}
	if err := store.recoverLeases(); err != nil {
		store.close()
		return nil, err
	}
	p := &Pool{cfg: cfg, key: key, base: base, store: store, notify: make(chan struct{})}
	if p.retired, err = store.retireExhausted(cfg.MaxUses); err != nil {
		store.close()
		return nil, err
	}
	snapshot, err := store.snapshot(cfg.MaxUses)
	if err != nil {
		store.close()
		return nil, err
	}
	p.registered, p.idle, p.inUse, p.registering = snapshot.Registered, snapshot.Idle, snapshot.InUse, snapshot.Registering
	return p, nil
}

func (p *Pool) Close() error {
	if p == nil || p.store == nil {
		return nil
	}
	return p.store.close()
}

// Inspect reads the persisted device inventory without registering, leasing or
// contacting the Anisette service. Persisted devices are idle when no active
// in-process pool owns them.
func Inspect(cfg Config) (Snapshot, error) {
	store, err := openDeviceStore(cfg)
	if err != nil {
		return Snapshot{}, err
	}
	defer store.close()
	return store.snapshot(cfg.MaxUses)
}

func deviceStorage(cfg Config) (Config, string, string, error) {
	cfg = normalizedConfig(cfg)
	if cfg.Root == "" {
		return Config{}, "", "", errors.New("device root is required")
	}
	root, err := filepath.Abs(cfg.Root)
	if err != nil {
		return Config{}, "", "", err
	}
	cfg.Root = filepath.Clean(root)
	u, err := url.Parse(cfg.Origin)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1"))) {
		return Config{}, "", "", errors.New("invalid anisette origin")
	}
	keySum := sha256.Sum256([]byte(strings.TrimRight(cfg.Origin, "/")))
	key := hex.EncodeToString(keySum[:])[:24]
	return cfg, key, filepath.Join(cfg.Root, key, "devices"), nil
}

// ClearPersistentDevices removes only persisted device slots for one Anisette
// origin. It deliberately preserves result JSONL files and other origin keys.
// The caller must ensure that no in-process Pool is active for this root.
func ClearPersistentDevices(cfg Config) (Snapshot, error) {
	store, err := openDeviceStore(cfg)
	if err != nil {
		return Snapshot{}, err
	}
	defer store.close()
	before, err := store.snapshot(cfg.MaxUses)
	if err != nil {
		return Snapshot{}, err
	}
	if _, err := store.clear(); err != nil {
		return Snapshot{}, err
	}
	// Legacy JSON files were imported once. Remove only the validated device
	// directory so a later clear cannot resurrect them.
	legacy := filepath.Join(store.root, store.key, "devices")
	if info, statErr := os.Lstat(legacy); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return Snapshot{}, errors.New("unsafe device storage path")
		}
		entries, err := os.ReadDir(legacy)
		if err != nil {
			return Snapshot{}, err
		}
		for _, entry := range entries {
			slot, parseErr := strconv.Atoi(entry.Name())
			if parseErr != nil || slot < 1 || !entry.IsDir() {
				continue
			}
			if err := os.RemoveAll(filepath.Join(legacy, entry.Name())); err != nil {
				return Snapshot{}, err
			}
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return Snapshot{}, statErr
	}
	return before, nil
}
func (p *Pool) path(slot int) string {
	return filepath.Join(p.base, fmt.Sprintf("%02d", slot), p.key+".json")
}
func (p *Pool) load(slot int) (deviceState, int, bool) {
	b, e := os.ReadFile(p.path(slot))
	if e != nil {
		return deviceState{}, 0, false
	}
	var env stateEnvelope
	if json.Unmarshal(b, &env) != nil || env.Schema != 3 || env.Origin != strings.TrimRight(p.cfg.Origin, "/") || !env.State.Profile.valid() {
		return deviceState{}, 0, false
	}
	id, e := base64.StdEncoding.DecodeString(env.State.Identifier)
	if e != nil || len(id) != 16 {
		return deviceState{}, 0, false
	}
	if env.State.ADIPB != nil {
		v, e := base64.StdEncoding.DecodeString(*env.State.ADIPB)
		if e != nil || len(v) == 0 {
			return deviceState{}, 0, false
		}
	}
	return env.State, max(0, env.Uses), true
}
func (p *Pool) save(slot, uses int, st deviceState) error {
	dir := filepath.Dir(p.path(slot))
	if e := os.MkdirAll(dir, 0700); e != nil {
		return e
	}
	_ = os.Chmod(dir, 0700)
	b, e := json.Marshal(stateEnvelope{Schema: 3, Origin: strings.TrimRight(p.cfg.Origin, "/"), Uses: uses, State: st})
	if e != nil {
		return e
	}
	tmp, e := os.CreateTemp(dir, ".anisette-*.tmp")
	if e != nil {
		return e
	}
	name := tmp.Name()
	defer os.Remove(name)
	if e = tmp.Chmod(0600); e == nil {
		_, e = tmp.Write(b)
	}
	if e == nil {
		e = tmp.Sync()
	}
	ce := tmp.Close()
	if e == nil {
		e = ce
	}
	if e != nil {
		return e
	}
	if e = os.Rename(name, p.path(slot)); e != nil {
		return e
	}
	return os.Chmod(p.path(slot), 0600)
}
func (p *Pool) Snapshot() Snapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := Snapshot{Retired: p.retired, RegisterErrors: p.registerErrors}
	if p.store != nil {
		s.Registered = p.registered
		s.Available = p.registered
		s.Idle = p.idle
		s.InUse = p.inUse
		s.Registering = p.registering
		return s
	}
	for _, d := range p.devices {
		if d.state.ADIPB != nil && !d.retired {
			s.Registered++
			s.Available++
			if !d.inUse {
				s.Idle++
			}
		}
		if d.inUse && d.state.ADIPB != nil {
			s.InUse++
		}
		if d.registering {
			s.Registering++
		}
	}
	return s
}
func (p *Pool) signalLocked() {
	close(p.notify)
	p.notify = make(chan struct{})
}
func (p *Pool) Acquire(ctx context.Context, providerProxy *proxyfetch.Endpoint) (*Lease, error) {
	for {
		p.mu.Lock()
		state, slot, uses, ok, err := p.store.claimIdle(ctx, p.cfg.MaxUses)
		if err != nil {
			p.mu.Unlock()
			return nil, err
		}
		if ok {
			p.idle--
			p.inUse++
			d := &device{slot: slot, uses: uses, inUse: true, state: state}
			p.mu.Unlock()
			return &Lease{pool: p, dev: d}, nil
		}
		if p.registered+p.registering < p.cfg.Capacity {
			p.registering++
			p.mu.Unlock()
			return p.registerReserved(ctx, providerProxy)
		}
		wait := p.notify
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-wait:
		}
	}
}

// Register creates one new persistent device without borrowing an existing
// idle identity. Standalone pool initialization uses it to fill only the gap.
func (p *Pool) Register(ctx context.Context, providerProxy *proxyfetch.Endpoint) (*Lease, error) {
	p.mu.Lock()
	if p.registered+p.registering >= p.cfg.Capacity {
		p.mu.Unlock()
		return nil, errDeviceCapacity
	}
	p.registering++
	p.mu.Unlock()
	return p.registerReserved(ctx, providerProxy)
}

func (p *Pool) registerReserved(ctx context.Context, providerProxy *proxyfetch.Endpoint) (*Lease, error) {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		p.registrationFailed(0)
		return nil, err
	}
	profile := localDeviceProfile(id)
	p.mu.Lock()
	slot, err := p.store.reserveRegistration(ctx, p.cfg.Capacity, id, profile)
	p.mu.Unlock()
	if err != nil {
		p.registrationFailed(0)
		return nil, err
	}
	d := &device{slot: slot, inUse: true, registering: true, state: deviceState{Identifier: base64.StdEncoding.EncodeToString(id), Profile: profile}}
	if err := p.provision(ctx, d, providerProxy); err != nil {
		p.registrationFailed(slot)
		return nil, err
	}
	identity, err := p.identity(ctx, d, providerProxy)
	if err != nil {
		p.registrationFailed(slot)
		return nil, err
	}
	p.mu.Lock()
	err = p.store.markReady(ctx, slot)
	p.mu.Unlock()
	if err != nil {
		p.registrationFailed(slot)
		return nil, err
	}
	d.identity = cloneIdentity(identity)
	d.headerExpiry = time.Now().Add(p.cfg.HeaderTTL)
	p.mu.Lock()
	d.registering = false
	p.registering--
	p.registered++
	p.inUse++
	p.signalLocked()
	p.mu.Unlock()
	return &Lease{pool: p, dev: d}, nil
}

func (p *Pool) registrationFailed(slot int) {
	p.mu.Lock()
	if slot > 0 && p.store != nil {
		// Keep failure cleanup serialized with reservation, claim and successful
		// persistence. Concurrent DELETEs used to contend with new reservation
		// transactions, leak registering rows and turn a transient upstream
		// failure into local device-capacity errors during the startup wave.
		_ = p.store.failRegistration(slot)
	}
	p.registering--
	p.registerErrors++
	p.signalLocked()
	p.mu.Unlock()
}

func (l *Lease) Slot() int  { return l.dev.slot }
func (l *Lease) Uses() int  { return l.dev.uses }
func (l *Lease) Limit() int { return l.pool.cfg.MaxUses }
func (l *Lease) Complete() bool {
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	l.dev.uses++
	retired, _ := l.pool.store.completeUse(l.dev.slot, l.dev.uses, l.pool.cfg.MaxUses, l.dev.state)
	if retired {
		l.dev.retired = true
		l.pool.retired++
		l.pool.registered--
		return true
	}
	return false
}
func (l *Lease) Close() {
	if l == nil || l.pool == nil {
		return
	}
	l.pool.mu.Lock()
	if !l.released {
		l.released = true
		l.dev.inUse = false
		l.pool.inUse--
		if l.dev.retired {
			// Complete removed the exhausted row transactionally.
		} else {
			_ = l.pool.store.release(l.dev.slot)
			l.pool.idle++
		}
		l.pool.signalLocked()
	}
	l.pool.mu.Unlock()
}

// InvalidateHeaders expires only the cached public headers. The registered
// device and its persisted provisioning material remain available.
func (l *Lease) InvalidateHeaders() {
	if l == nil || l.pool == nil {
		return
	}
	l.pool.mu.Lock()
	l.dev.identity = nil
	l.dev.headerUses = 0
	l.dev.headerExpiry = time.Time{}
	l.pool.signalLocked()
	l.pool.mu.Unlock()
}

func (l *Lease) Identity(ctx context.Context, providerProxy *proxyfetch.Endpoint) (Identity, error) {
	for {
		l.pool.mu.Lock()
		now := time.Now()
		if l.dev.identity != nil && now.Before(l.dev.headerExpiry) && l.dev.headerUses < l.pool.cfg.HeaderMaxUses {
			l.dev.headerUses++
			v := cloneIdentity(l.dev.identity)
			l.pool.mu.Unlock()
			return v, nil
		}
		if !l.dev.headerLoading {
			l.dev.headerLoading = true
			l.pool.mu.Unlock()
			v, err := l.pool.identity(ctx, l.dev, providerProxy)
			l.pool.mu.Lock()
			l.dev.headerLoading = false
			if err == nil {
				l.dev.identity = cloneIdentity(v)
				l.dev.headerUses = 1
				l.dev.headerExpiry = time.Now().Add(l.pool.cfg.HeaderTTL)
			}
			l.pool.signalLocked()
			l.pool.mu.Unlock()
			return v, err
		}
		wait := l.pool.notify
		l.pool.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-wait:
		}
	}
}

func cloneIdentity(src Identity) Identity {
	dst := make(Identity, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

type clientInfo struct {
	ClientInfo string `json:"client_info"`
	UserAgent  string `json:"user_agent"`
}

func (p *Pool) client(ctx context.Context, ep *proxyfetch.Endpoint) (*http.Client, *http.Transport, error) {
	return newHTTPClient(ep, p.cfg.Timeout)
}
func readLimited(resp *http.Response) ([]byte, error) {
	defer resp.Body.Close()
	b, e := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if e != nil {
		return nil, e
	}
	if len(b) > maxBody {
		return nil, errors.New("response too large")
	}
	if resp.StatusCode != 200 {
		return nil, &Error{Stage: "http", HTTP: resp.StatusCode}
	}
	return b, nil
}
func (p *Pool) request(ctx context.Context, client *http.Client, method, u string, body []byte, headers map[string]string) ([]byte, error) {
	req, e := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if e != nil {
		return nil, e
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, e := client.Do(req)
	if e != nil {
		return nil, e
	}
	return readLimited(resp)
}
func (p *Pool) getClientInfo(ctx context.Context, c *http.Client) (clientInfo, error) {
	b, e := p.request(ctx, c, "GET", strings.TrimRight(p.cfg.Origin, "/")+"/v3/client_info", nil, nil)
	if e != nil {
		return clientInfo{}, e
	}
	var v clientInfo
	if json.Unmarshal(b, &v) != nil || v.ClientInfo == "" || v.UserAgent == "" || strings.ContainsAny(v.ClientInfo+v.UserAgent, "\r\n") {
		return v, &Error{Stage: "client_info_format"}
	}
	return v, nil
}
func appleHeaders(info clientInfo, st deviceState) map[string]string {
	id, _ := base64.StdEncoding.DecodeString(st.Identifier)
	sum := sha256.Sum256(id)
	uuid := fmt.Sprintf("%x-%x-%x-%x-%x", id[0:4], id[4:6], id[6:8], id[8:10], id[10:16])
	return map[string]string{"X-Mme-Client-Info": info.ClientInfo, "User-Agent": info.UserAgent, "Content-Type": "text/x-xml-plist", "X-Apple-I-MD-LU": hex.EncodeToString(sum[:]), "X-Mme-Device-Id": uuid, "X-Apple-I-Client-Time": time.Now().UTC().Format("2006-01-02T15:04:05Z"), "X-Apple-I-TimeZone": "UTC", "X-Apple-Locale": "en_US"}
}
func plistMap(data []byte) (map[string]any, error) {
	var v map[string]any
	_, e := plist.Unmarshal(data, &v)
	return v, e
}
func mapValue(v any) (map[string]any, bool) { m, ok := v.(map[string]any); return m, ok }
func stringValue(v any) (string, bool)      { s, ok := v.(string); return s, ok }
func intValue(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case uint64:
		return int(n), true
	case uint:
		return int(n), true
	default:
		return 0, false
	}
}
func (p *Pool) applePlist(ctx context.Context, c *http.Client, u string, st deviceState, info clientInfo, fields map[string]any) (map[string]any, error) {
	body, e := plist.Marshal(map[string]any{"Header": map[string]any{}, "Request": fields}, plist.XMLFormat)
	if e != nil {
		return nil, e
	}
	b, e := p.request(ctx, c, "POST", u, body, appleHeaders(info, st))
	if e != nil {
		return nil, e
	}
	doc, e := plistMap(b)
	if e != nil {
		return nil, e
	}
	res, ok := mapValue(doc["Response"])
	if !ok {
		return nil, &Error{Stage: "provisioning_format"}
	}
	if status, ok := mapValue(res["Status"]); ok {
		if ec, ok := intValue(status["ec"]); ok && ec != 0 {
			return nil, &Error{Stage: "provisioning", Code: ec}
		}
	}
	return res, nil
}
func (p *Pool) provision(ctx context.Context, d *device, ep *proxyfetch.Endpoint) error {
	if p.cfg.Mock {
		v := base64.StdEncoding.EncodeToString([]byte("pure-go-mock-adi"))
		return p.persistProvisioned(d, v)
	}
	client, tr, e := p.client(ctx, ep)
	if e != nil {
		return e
	}
	defer tr.CloseIdleConnections()
	// Keep the provider health/format check, but never let its cached machine
	// identity replace the locally generated identity fixed at registration.
	_, e = p.getClientInfo(ctx, client)
	if e != nil {
		return e
	}
	info := d.state.Profile.clientInfo()
	b, e := p.request(ctx, client, "GET", p.cfg.LookupURL, nil, appleHeaders(info, d.state))
	if e != nil {
		return e
	}
	lookup, e := plistMap(b)
	if e != nil {
		return e
	}
	urls, ok := mapValue(lookup["urls"])
	if !ok {
		return &Error{Stage: "lookup_format"}
	}
	origin, _ := url.Parse(p.cfg.Origin)
	scheme := "wss"
	if origin.Scheme == "http" {
		scheme = "ws"
	}
	wsURL := scheme + "://" + origin.Host + strings.TrimRight(origin.Path, "/") + "/v3/provisioning_session"
	conn, resp, e := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPClient: client, CompressionMode: websocket.CompressionDisabled})
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	if e != nil {
		return &Error{Stage: "websocket", Err: e}
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	conn.SetReadLimit(maxBody)
	for i := 0; i < 8; i++ {
		_, raw, e := conn.Read(ctx)
		if e != nil {
			return &Error{Stage: "provisioning_receive", Err: e}
		}
		var msg map[string]any
		if json.Unmarshal(raw, &msg) != nil {
			return &Error{Stage: "provisioning_message"}
		}
		kind, _ := stringValue(msg["result"])
		reply := map[string]any{}
		switch kind {
		case "GiveIdentifier":
			reply["identifier"] = d.state.Identifier
		case "GiveStartProvisioningData":
			u, ok := stringValue(urls["midStartProvisioning"])
			if !ok {
				return &Error{Stage: "lookup_format"}
			}
			res, e := p.applePlist(ctx, client, u, d.state, info, map[string]any{})
			if e != nil {
				return e
			}
			reply["spim"] = res["spim"]
		case "GiveEndProvisioningData":
			u, ok := stringValue(urls["midFinishProvisioning"])
			if !ok {
				return &Error{Stage: "lookup_format"}
			}
			res, e := p.applePlist(ctx, client, u, d.state, info, map[string]any{"cpim": msg["cpim"]})
			if e != nil {
				return e
			}
			reply["ptm"] = res["ptm"]
			reply["tk"] = res["tk"]
		case "ProvisioningSuccess":
			adi, ok := stringValue(msg["adi_pb"])
			raw, e := base64.StdEncoding.DecodeString(adi)
			if !ok || e != nil || len(raw) == 0 {
				return &Error{Stage: "invalid_state"}
			}
			return p.persistProvisioned(d, adi)
		default:
			return &Error{Stage: "provisioning_message"}
		}
		out, _ := json.Marshal(reply)
		if e = conn.Write(ctx, websocket.MessageText, out); e != nil {
			return &Error{Stage: "provisioning_send", Err: e}
		}
	}
	return &Error{Stage: "provisioning_incomplete"}
}

func (p *Pool) persistProvisioned(d *device, adi string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	d.state.ADIPB = &adi
	if p.store == nil {
		return p.save(d.slot, d.uses, d.state)
	}
	raw, err := base64.StdEncoding.DecodeString(adi)
	if err != nil {
		return err
	}
	return p.store.finishRegistration(context.Background(), d.slot, raw)
}

func (p *Pool) identity(ctx context.Context, d *device, ep *proxyfetch.Endpoint) (Identity, error) {
	if p.cfg.Mock {
		id, _ := base64.StdEncoding.DecodeString(d.state.Identifier)
		return mockIdentity(id, d.state.Profile), nil
	}
	client, tr, e := p.client(ctx, ep)
	if e != nil {
		return nil, e
	}
	defer tr.CloseIdleConnections()
	_, e = p.getClientInfo(ctx, client)
	if e != nil {
		return nil, e
	}
	info := d.state.Profile.clientInfo()
	payload, _ := json.Marshal(map[string]any{"identifier": d.state.Identifier, "adi_pb": d.state.ADIPB})
	b, e := p.request(ctx, client, "POST", strings.TrimRight(p.cfg.Origin, "/")+"/v3/get_headers", payload, map[string]string{"Content-Type": "application/json", "User-Agent": info.UserAgent})
	if e != nil {
		return nil, e
	}
	var result map[string]any
	if json.Unmarshal(b, &result) != nil || result["result"] != "Headers" {
		return nil, &Error{Stage: "get_headers_format"}
	}
	identity := Identity{}
	for k, v := range appleHeaders(info, d.state) {
		identity[k] = v
	}
	for _, k := range []string{"X-Apple-I-MD", "X-Apple-I-MD-M", "X-Apple-I-MD-RINFO"} {
		v, ok := stringValue(result[k])
		if !ok || v == "" {
			return nil, &Error{Stage: "get_headers_format"}
		}
		identity[k] = v
	}
	identity["X-Apple-I-SRL-NO"] = "0"
	return identity, nil
}
func mockIdentity(id []byte, profile deviceProfile) Identity {
	sum := sha256.Sum256(id)
	uuid := fmt.Sprintf("%x-%x-%x-%x-%x", id[0:4], id[4:6], id[6:8], id[8:10], id[10:16])
	return Identity{"X-Apple-I-MD": "mock-md", "X-Apple-I-MD-M": "mock-mdm", "X-Apple-I-MD-RINFO": "17106176", "X-Apple-I-MD-LU": hex.EncodeToString(sum[:]), "X-Mme-Device-Id": uuid, "X-Mme-Client-Info": profile.ClientInfo, "User-Agent": profile.UserAgent, "X-Apple-Locale": "en_US"}
}
