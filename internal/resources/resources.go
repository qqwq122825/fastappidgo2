// Package resources measures resources belonging to this Go process, not the
// browser, proxy provider, remote target or whole operating system.
package resources

import (
	"math"
	"runtime"
	"sync"
	"time"
)

// MinCPUSampleWindow prevents millisecond-scale final samples from presenting
// scheduler/getrusage granularity as a misleading instantaneous CPU peak.
const MinCPUSampleWindow = 250 * time.Millisecond

// Stats is one process sample. CPUPercent uses one logical core = 100%, so it
// may exceed 100. CPUMachinePercent divides that value by CPUCores. RSSBytes is
// zero when current resident memory is unavailable (including Darwin); it must
// not be confused with RSSPeakBytes. OpenFDs is -1 when unsupported/unavailable.
// Instantaneous CPU and CPU peak update only for windows >=250ms. Shorter
// samples retain the last accepted instantaneous value/window and CPU peak,
// while average CPU and all memory/goroutine/FD/sample-count fields update.
// CPUSampleWindowMS is the window of the last accepted instantaneous sample;
// it is zero until the first valid window, not the time since the last call.
type Stats struct {
	CPUPercent        float64 `json:"cpu_percent"`
	CPUSampleWindowMS float64 `json:"cpu_sample_window_ms"`
	CPUAveragePercent float64 `json:"cpu_average_percent"`
	CPUPeakPercent    float64 `json:"cpu_peak_percent"`
	CPUUsedCores      float64 `json:"cpu_used_cores"`
	CPUAverageCores   float64 `json:"cpu_average_cores"`
	CPUPeakCores      float64 `json:"cpu_peak_cores"`
	CPUMachinePercent float64 `json:"cpu_machine_percent"`
	RSSBytes          uint64  `json:"rss_bytes"`
	RSSPeakBytes      uint64  `json:"rss_peak_bytes"`
	HeapBytes         uint64  `json:"heap_bytes"`
	Goroutines        int     `json:"goroutines"`
	GoroutinesPeak    int     `json:"goroutines_peak"`
	OpenFDs           int     `json:"open_fds"`
	CPUCores          int     `json:"cpu_cores"`
	GOMAXPROCS        int     `json:"gomaxprocs"`
	Samples           uint64  `json:"samples"`
}

// Sampler is safe for concurrent callers. Sampling once per second is normally
// sufficient; the owner controls the cadence and decides when to reset a run.
type Sampler struct {
	mu             sync.Mutex
	started        time.Time
	last           time.Time
	initialCPU     time.Duration
	lastCPU        time.Duration
	cpuAvailable   bool
	samples        uint64
	peakCPU        float64
	instantCPU     float64
	averageCPU     float64
	cpuWindow      time.Duration
	peakRSS        uint64
	peakGoroutines int
}

func New() *Sampler {
	cpu, rss, ok := readUsage()
	now := time.Now()
	return &Sampler{started: now, last: now, initialCPU: cpu, lastCPU: cpu, cpuAvailable: ok, peakRSS: rss}
}

func percentage(cpu time.Duration, wall time.Duration) float64 {
	if cpu < 0 || wall <= 0 {
		return 0
	}
	result := float64(cpu) / float64(wall) * 100
	if math.IsNaN(result) || math.IsInf(result, 0) {
		return 0
	}
	return result
}

// sampleCPU must be called with s.mu held. Its separate CPU/time inputs make
// short-window behavior deterministic to test without a busy CPU workload.
func (s *Sampler) sampleCPU(cpu time.Duration, now time.Time, available bool) {
	if available && s.cpuAvailable {
		s.averageCPU = percentage(cpu-s.initialCPU, now.Sub(s.started))
		window := now.Sub(s.last)
		// The primer sample is always zero. In particular, do not advance lastCPU
		// or last for rejected short windows: their CPU time belongs to the next
		// sufficiently long interval rather than disappearing from measurements.
		if s.samples > 0 && window >= MinCPUSampleWindow {
			s.instantCPU = percentage(cpu-s.lastCPU, window)
			s.cpuWindow = window
			s.peakCPU = max(s.peakCPU, s.instantCPU)
			s.lastCPU = cpu
			s.last = now
		}
	} else if available {
		s.initialCPU = cpu
		s.started = now
		s.lastCPU = cpu
		s.last = now
		s.instantCPU = 0
		s.averageCPU = 0
		s.cpuWindow = 0
		s.cpuAvailable = true
	}
	// A failed OS read retains the baseline and last known values, so a later
	// successful read still includes the whole interval instead of losing CPU.
	s.samples++
}

func (s *Sampler) Sample() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	cpu, peakRSS, available := readUsage()
	s.sampleCPU(cpu, time.Now(), available)
	s.peakRSS = max(s.peakRSS, peakRSS)
	rss := currentRSS()
	s.peakRSS = max(s.peakRSS, rss)
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	goroutines := runtime.NumGoroutine()
	s.peakGoroutines = max(s.peakGoroutines, goroutines)
	cores := max(runtime.NumCPU(), 1)
	return Stats{
		CPUPercent: s.instantCPU, CPUSampleWindowMS: float64(s.cpuWindow) / float64(time.Millisecond), CPUAveragePercent: s.averageCPU, CPUPeakPercent: s.peakCPU,
		CPUUsedCores: s.instantCPU / 100, CPUAverageCores: s.averageCPU / 100, CPUPeakCores: s.peakCPU / 100,
		CPUMachinePercent: s.instantCPU / float64(cores), RSSBytes: rss, RSSPeakBytes: s.peakRSS,
		HeapBytes: mem.HeapAlloc, Goroutines: goroutines, GoroutinesPeak: s.peakGoroutines,
		OpenFDs: openFDs(), CPUCores: cores, GOMAXPROCS: runtime.GOMAXPROCS(0), Samples: s.samples,
	}
}
