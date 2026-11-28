package resources

import (
	"encoding/json"
	"math"
	"runtime"
	"sync"
	"testing"
	"time"
)

func TestSample(t *testing.T) {
	sampler := New()
	first := sampler.Sample()
	if first.CPUPercent != 0 || first.Samples != 1 {
		t.Fatalf("bad first CPU sample: %+v", first)
	}
	if first.HeapBytes == 0 || first.Goroutines < 1 || first.CPUCores != runtime.NumCPU() || first.GOMAXPROCS != runtime.GOMAXPROCS(0) {
		t.Fatalf("missing runtime information: %+v", first)
	}
	time.Sleep(300 * time.Millisecond)
	second := sampler.Sample()
	if second.Samples != 2 || second.CPUPercent < 0 || second.CPUAveragePercent < 0 || second.CPUPeakPercent < second.CPUPercent {
		t.Fatalf("bad interval sample: %+v", second)
	}
	if math.IsInf(second.CPUPercent, 0) || math.IsNaN(second.CPUPercent) {
		t.Fatal("CPU sample is not finite")
	}
	if second.CPUMachinePercent != second.CPUPercent/float64(second.CPUCores) {
		t.Fatal("incorrect machine-normalized CPU")
	}
	if second.CPUUsedCores != second.CPUPercent/100 || second.CPUAverageCores != second.CPUAveragePercent/100 || second.CPUPeakCores != second.CPUPeakPercent/100 {
		t.Fatal("incorrect CPU core equivalents")
	}
	if second.RSSPeakBytes < first.RSSPeakBytes || second.GoroutinesPeak < second.Goroutines {
		t.Fatal("nonmonotonic peak")
	}
	if runtime.GOOS == "darwin" && second.RSSBytes != 0 {
		t.Fatal("Darwin current RSS must be explicitly unknown, not Maxrss")
	}
	if runtime.GOOS == "linux" && second.RSSBytes == 0 {
		t.Fatal("Linux current RSS unavailable")
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		if second.RSSPeakBytes == 0 || second.OpenFDs < 0 {
			t.Fatalf("missing OS information: %+v", second)
		}
	}
	encoded, err := json.Marshal(second)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"cpu_percent", "cpu_sample_window_ms", "cpu_average_percent", "cpu_peak_percent", "cpu_used_cores", "cpu_average_cores", "cpu_peak_cores", "cpu_machine_percent", "rss_bytes", "rss_peak_bytes", "heap_bytes", "goroutines", "goroutines_peak", "open_fds", "cpu_cores", "gomaxprocs", "samples"} {
		if _, ok := fields[name]; !ok {
			t.Fatalf("missing JSON field %s", name)
		}
	}
}

func TestConcurrentSample(t *testing.T) {
	sampler := New()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); sampler.Sample() }()
	}
	wg.Wait()
	if got := sampler.Sample().Samples; got != 9 {
		t.Fatalf("lost samples: %d", got)
	}
}

func TestShortWindowRetainsInstantPeakAndAccumulatedCPU(t *testing.T) {
	started := time.Unix(100, 0)
	sampler := &Sampler{started: started, last: started, cpuAvailable: true}
	sampler.sampleCPU(0, started, true) // primer, always zero
	if sampler.instantCPU != 0 || sampler.samples != 1 {
		t.Fatal("primer must be zero")
	}
	sampler.sampleCPU(100*time.Millisecond, started.Add(time.Second), true)
	if sampler.instantCPU != 10 || sampler.peakCPU != 10 || sampler.cpuWindow != time.Second {
		t.Fatalf("valid sample: %+v", sampler)
	}
	lastCPU, last := sampler.lastCPU, sampler.last
	// 10ms CPU in a 1ms tail would naively report 1000%; preserve the 10%
	// accepted interval while updating average over the actual complete run.
	sampler.sampleCPU(110*time.Millisecond, started.Add(1001*time.Millisecond), true)
	if sampler.instantCPU != 10 || sampler.peakCPU != 10 || sampler.cpuWindow != time.Second {
		t.Fatalf("short tail changed instantaneous CPU: %+v", sampler)
	}
	if sampler.lastCPU != lastCPU || sampler.last != last {
		t.Fatal("short sample consumed the pending CPU/time baseline")
	}
	if sampler.averageCPU <= 10 || sampler.samples != 3 {
		t.Fatal("short sample did not update average/count")
	}
	sampler.sampleCPU(160*time.Millisecond, started.Add(1300*time.Millisecond), true)
	if sampler.instantCPU != 20 || sampler.peakCPU != 20 || sampler.cpuWindow != 300*time.Millisecond {
		t.Fatalf("CPU from short sample was lost: %+v", sampler)
	}
}

func TestMinimumCPUWindowAndFailedRead(t *testing.T) {
	started := time.Unix(100, 0)
	sampler := &Sampler{started: started, last: started, cpuAvailable: true}
	sampler.sampleCPU(0, started, true)
	sampler.sampleCPU(20*time.Millisecond, started.Add(249*time.Millisecond), true)
	if sampler.instantCPU != 0 || sampler.cpuWindow != 0 || sampler.lastCPU != 0 {
		t.Fatal("249ms sample should be rejected")
	}
	sampler.sampleCPU(25*time.Millisecond, started.Add(250*time.Millisecond), true)
	if sampler.instantCPU != 10 || sampler.cpuWindow != 250*time.Millisecond {
		t.Fatal("exactly250ms should be accepted")
	}
	sampler.sampleCPU(0, started.Add(500*time.Millisecond), false)
	if sampler.instantCPU != 10 || sampler.lastCPU != 25*time.Millisecond {
		t.Fatal("failed read destroyed baseline")
	}
	sampler.sampleCPU(75*time.Millisecond, started.Add(750*time.Millisecond), true)
	if sampler.instantCPU != 10 || sampler.averageCPU != 10 || sampler.cpuWindow != 500*time.Millisecond {
		t.Fatal("recovered read lost accumulated CPU")
	}
}

func TestShortSampleRefreshesOtherStats(t *testing.T) {
	sampler := New()
	_ = sampler.Sample()
	valid := sampler.Sample()
	short := sampler.Sample()
	if short.CPUPercent != valid.CPUPercent || short.CPUPeakPercent != valid.CPUPeakPercent || short.CPUSampleWindowMS != valid.CPUSampleWindowMS {
		t.Fatal("short sample should retain accepted instantaneous CPU")
	}
	if short.Samples != valid.Samples+1 || short.HeapBytes == 0 || short.Goroutines < 1 {
		t.Fatal("short sample did not refresh count/runtime data")
	}
}
