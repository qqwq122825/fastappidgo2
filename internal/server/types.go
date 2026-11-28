package server

import (
	"context"
	"sync"
	"time"

	"concurrentgo/internal/proxyfetch"
	"concurrentgo/internal/resources"
)

const MaxConcurrency = 4000
const MaxTotal = 10000
const DefaultTarget = "https://www.google.com/"
const DefaultResponseMode = "status_only"
const ProxyTestMode = "proxy_test"
const AccountVerificationMode = "account_verification"

type Config struct {
	ProxyAPIURL       string
	ProxySettingsPath string
	DeviceRoot        string
	VerificationMock  bool
}

type Request struct {
	Mode               string   `json:"mode"`
	Accounts           []string `json:"accounts"`
	DeviceMaxUses      int      `json:"device_max_uses"`
	HeaderMaxUses      int      `json:"header_max_uses"`
	RegisterWorkers    int      `json:"register_workers"`
	VerifyWeb          bool     `json:"verify_web"`
	AnisetteProxy      bool     `json:"anisette_proxy"`
	NetworkDiagnostics bool     `json:"network_diagnostics"`
	ResponseMode       string   `json:"response_mode"`
	ProxyTTLSeconds    int      `json:"proxy_ttl_seconds"`
	ProxyCount         int      `json:"proxy_count"`
	ProxyAPIURL        string   `json:"proxy_api_url"`
	Total              int      `json:"total"`
	Concurrency        int      `json:"concurrency"`
	TargetURL          string   `json:"target_url"`
	TimeoutSeconds     int      `json:"timeout_seconds"`
	MaxAttempts        int      `json:"max_attempts"`
	SavedAccountFileID string   `json:"saved_account_file_id,omitempty"`

	deviceRoot       string
	verificationMock bool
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
	Timing               proxyfetch.Timing     `json:"timing"`
	ID                   int                   `json:"id"`
	Status               string                `json:"status"`
	Attempt              int                   `json:"attempt"`
	Proxy                string                `json:"proxy"`
	HTTPStatus           int                   `json:"http_status"`
	LatencyMS            int64                 `json:"latency_ms"`
	Error                string                `json:"error,omitempty"`
	ErrorCode            string                `json:"error_code,omitempty"`
	UpdatedAt            time.Time             `json:"updated_at"`
	Attempts             []Attempt             `json:"attempts,omitempty"`
	Account              string                `json:"account,omitempty"`
	VerificationStatus   string                `json:"verification_status,omitempty"`
	DeviceID             string                `json:"device_id,omitempty"`
	DeviceUses           int                   `json:"device_uses,omitempty"`
	DeviceLimit          int                   `json:"device_limit,omitempty"`
	AppleEC              *int                  `json:"apple_ec,omitempty"`
	Detail               string                `json:"detail,omitempty"`
	VerificationKind     string                `json:"verification_kind,omitempty"`
	VerificationStage    string                `json:"verification_stage,omitempty"`
	VerificationAttempts []VerificationAttempt `json:"verification_attempts,omitempty"`
	TotalElapsedMS       int64                 `json:"total_elapsed_ms"`
}
type Snapshot struct {
	Mode                    string         `json:"mode"`
	VerificationStatus      map[string]int `json:"verification_statuses,omitempty"`
	VerificationDiagnostics map[string]int `json:"verification_diagnostics,omitempty"`
	DeviceRegistered        int            `json:"device_registered,omitempty"`
	DeviceAvailable         int            `json:"device_available,omitempty"`
	DeviceIdle              int            `json:"device_idle,omitempty"`
	DeviceInUse             int            `json:"device_in_use,omitempty"`
	DeviceRegistering       int            `json:"device_registering,omitempty"`
	PeakDeviceRegistering   int            `json:"peak_device_registering,omitempty"`
	DeviceRegisterWorkers   int            `json:"device_register_workers,omitempty"`
	DeviceRetired           int            `json:"device_retired,omitempty"`
	RegisterErrors          int            `json:"register_errors,omitempty"`
	ProxyIdle               int            `json:"proxy_idle,omitempty"`
	ProxyInUse              int            `json:"proxy_in_use,omitempty"`
	ProxyLeases             int            `json:"proxy_leases,omitempty"`
	ProxyFetching           int            `json:"proxy_fetching,omitempty"`
	ProxyExpired            int            `json:"proxy_expired,omitempty"`
	ProxyDuplicates         int            `json:"proxy_duplicates,omitempty"`
	ProxyRejected           int            `json:"proxy_rejected,omitempty"`
	ResultFile              string         `json:"result_file,omitempty"`
	NetworkDiagnostics      bool           `json:"network_diagnostics"`
	ResponseMode            string         `json:"response_mode"`
	PrefetchMS              int64          `json:"prefetch_ms"`
	ExecutionMS             int64          `json:"execution_ms"`
	StartSpreadMS           float64        `json:"start_spread_ms"`
	FirstWaveSize           int            `json:"first_wave_size"`
	FirstWaveStarted        int            `json:"first_wave_started"`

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
	TaskCount            int             `json:"task_count,omitempty"`
	TaskOffset           int             `json:"task_offset,omitempty"`
	TaskLimit            int             `json:"task_limit,omitempty"`
	TaskPaged            bool            `json:"task_paged,omitempty"`
	UploadURL            string          `json:"upload_url,omitempty"`
}
type Run struct {
	mu                 sync.Mutex
	doneOnce           sync.Once
	state              Snapshot
	cancel             context.CancelFunc
	done               chan struct{}
	executionStarted   time.Time
	firstWaveStartedAt time.Time
	verificationQueue  map[string][]int
	queue              *verificationQueue
	request            Request
	ctx                context.Context
	started            bool
}

func (r *Run) closeDone() { r.doneOnce.Do(func() { close(r.done) }) }

func (r *Run) snapshot() Snapshot {
	return r.snapshotPage(0, 50, "all", "")
}

func (r *Run) snapshotPage(offset, limit int, filter, verdict string) Snapshot {
	r.mu.Lock()
	v := r.state
	if r.state.VerificationStatus != nil {
		v.VerificationStatus = make(map[string]int, len(r.state.VerificationStatus))
		for key, value := range r.state.VerificationStatus {
			v.VerificationStatus[key] = value
		}
	}
	if r.state.VerificationDiagnostics != nil {
		v.VerificationDiagnostics = make(map[string]int, len(r.state.VerificationDiagnostics))
		for key, value := range r.state.VerificationDiagnostics {
			v.VerificationDiagnostics[key] = value
		}
	}
	queue := r.queue
	if queue == nil {
		v.Tasks = make([]Task, len(r.state.Tasks))
		copy(v.Tasks, r.state.Tasks)
		for i := range v.Tasks {
			v.Tasks[i].Attempts = append([]Attempt(nil), v.Tasks[i].Attempts...)
			v.Tasks[i].AppleEC = cloneInt(v.Tasks[i].AppleEC)
			v.Tasks[i].VerificationAttempts = cloneVerificationAttempts(v.Tasks[i].VerificationAttempts)
		}
	}
	r.mu.Unlock()
	if queue != nil {
		summary, err := queue.summary(v.ID)
		if err == nil {
			v.Total = summary.Total
			v.Completed = summary.Completed
			v.Succeeded = summary.Succeeded
			v.Failed = summary.Failed
			v.Canceled = summary.Canceled
			v.VerificationStatus = summary.VerificationStatus
			v.VerificationDiagnostics = summary.VerificationDiagnostics
			if v.Status == "running" {
				v.Active = summary.Active
			}
		}
		tasks, total, err := queue.listTasks(v.ID, offset, limit, filter, verdict)
		if err == nil {
			v.Tasks = tasks
			v.TaskCount = total
			v.TaskOffset = max(0, offset)
			v.TaskLimit = limit
			v.TaskPaged = true
		}
		v.ResultFile = queue.path
		return v
	}
	return v
}

func cloneInt(value *int) *int {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func cloneVerificationAttempts(items []VerificationAttempt) []VerificationAttempt {
	result := append([]VerificationAttempt(nil), items...)
	for i := range result {
		result[i].AppleEC = cloneInt(result[i].AppleEC)
	}
	return result
}
