package server

import (
	"context"
	"sync"
	"time"

	"concurrentgo/internal/proxyfetch"
	"concurrentgo/internal/resources"
)

const MaxConcurrency = 2000
const MaxTotal = 10000
const DefaultTarget = "https://www.google.com/"
const DefaultResponseMode = "status_only"

type Config struct{ ProxyAPIURL string }

type Request struct {
	NetworkDiagnostics bool   `json:"network_diagnostics"`
	ResponseMode       string `json:"response_mode"`
	ProxyTTLSeconds    int    `json:"proxy_ttl_seconds"`
	ProxyCount         int    `json:"proxy_count"`
	ProxyAPIURL        string `json:"proxy_api_url"`
	Total              int    `json:"total"`
	Concurrency        int    `json:"concurrency"`
	TargetURL          string `json:"target_url"`
	TimeoutSeconds     int    `json:"timeout_seconds"`
	MaxAttempts        int    `json:"max_attempts"`
}
type Attempt struct {
	Timing     proxyfetch.Timing `json:"timing"`
	Attempt    int               `json:"attempt"`
	Proxy      string            `json:"proxy"`
	HTTPStatus int               `json:"http_status"`
	LatencyMS  int64             `json:"latency_ms"`
	Error      string            `json:"error,omitempty"`
	ErrorCode  string            `json:"error_code,omitempty"`
}
type Task struct {
	Timing     proxyfetch.Timing `json:"timing"`
	ID         int               `json:"id"`
	Status     string            `json:"status"`
	Attempt    int               `json:"attempt"`
	Proxy      string            `json:"proxy"`
	HTTPStatus int               `json:"http_status"`
	LatencyMS  int64             `json:"latency_ms"`
	Error      string            `json:"error,omitempty"`
	ErrorCode  string            `json:"error_code,omitempty"`
	UpdatedAt  time.Time         `json:"updated_at"`
	Attempts   []Attempt         `json:"attempts,omitempty"`
}
type Snapshot struct {
	NetworkDiagnostics bool    `json:"network_diagnostics"`
	ResponseMode       string  `json:"response_mode"`
	PrefetchMS         int64   `json:"prefetch_ms"`
	ExecutionMS        int64   `json:"execution_ms"`
	StartSpreadMS      float64 `json:"start_spread_ms"`
	FirstWaveSize      int     `json:"first_wave_size"`
	FirstWaveStarted   int     `json:"first_wave_started"`

	Resources            resources.Stats `json:"resources"`
	ProxyFetches         int             `json:"proxy_fetches"`
	ID                   string          `json:"id"`
	Status               string          `json:"status"`
	Phase                string          `json:"phase"`
	Total                int             `json:"total"`
	Concurrency          int             `json:"concurrency"`
	Completed            int             `json:"completed"`
	Succeeded            int             `json:"succeeded"`
	Failed               int             `json:"failed"`
	Canceled             int             `json:"canceled"`
	Active               int             `json:"active"`
	PeakActive           int             `json:"peak_active"`
	Requesting           int             `json:"requesting"`
	PeakRequesting       int             `json:"peak_requesting"`
	ProxyCount           int             `json:"proxy_count"`
	UniqueProxyEndpoints int             `json:"unique_proxy_endpoints"`
	StartedAt            time.Time       `json:"started_at"`
	FinishedAt           *time.Time      `json:"finished_at,omitempty"`
	Tasks                []Task          `json:"tasks"`
}
type Run struct {
	mu                 sync.Mutex
	state              Snapshot
	cancel             context.CancelFunc
	done               chan struct{}
	executionStarted   time.Time
	firstWaveStartedAt time.Time
}

func (r *Run) snapshot() Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	v := r.state
	v.Tasks = make([]Task, len(r.state.Tasks))
	copy(v.Tasks, r.state.Tasks)
	for i := range v.Tasks {
		v.Tasks[i].Attempts = append([]Attempt(nil), v.Tasks[i].Attempts...)
	}
	return v
}
