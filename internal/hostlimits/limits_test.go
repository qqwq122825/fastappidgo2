package hostlimits

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCheckSyntheticLimits(t *testing.T) {
	cases := []struct {
		name        string
		info        Info
		concurrency int
		fail        bool
	}{
		{"enough", Info{Supported: true, FDSoft: 4096, FDReserve: 256}, 2000, false},
		{"exact", Info{Supported: true, FDSoft: 2256, FDReserve: 256}, 2000, false},
		{"one short", Info{Supported: true, FDSoft: 2255, FDReserve: 256}, 2000, true},
		{"kernel cap", Info{Supported: true, FDSoft: 100000, FDKernelPerProcess: 2048, FDReserve: 256}, 2000, true},
		{"kernel higher", Info{Supported: true, FDSoft: 2256, FDKernelPerProcess: 100000, FDReserve: 256}, 2000, false},
		{"zero actual limit", Info{Supported: true, FDSoft: 0, FDReserve: 256}, 1, true},
		{"reserve exhausted", Info{Supported: true, FDSoft: 200, FDReserve: 256}, 1, true},
		{"default reserve", Info{Supported: true, FDSoft: 1000}, 1000, true},
		{"unsupported", Info{Supported: false}, 2000, false},
		{"invalid", Info{Supported: false}, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.info.Check(tc.concurrency)
			if (err != nil) != tc.fail {
				t.Fatalf("Check()=%v fail=%v", err, tc.fail)
			}
			if err != nil && tc.concurrency > 0 && (!strings.Contains(err.Error(), "ulimit -n 8192") || !strings.Contains(err.Error(), "LimitNOFILE=8192")) {
				t.Fatal("missing actionable nonmutating advice")
			}
		})
	}
}

func TestReadJSON(t *testing.T) {
	info := Read()
	if info.FDReserve != 256 {
		t.Fatalf("wrong reserve: %+v", info)
	}
	for _, value := range []uint64{info.FDSoft, info.FDHard, info.FDKernelPerProcess, info.FDSystemMax, info.FDSystemOpen} {
		if value > maxJSONInteger {
			t.Fatal("JSON unsafe integer")
		}
	}
	if info.Supported {
		effective := info.effectiveLimit()
		if effective > FDReserve && uint64(info.RecommendedConcurrency) > effective-FDReserve {
			t.Fatal("recommended concurrency exceeds observed budget")
		}
	}
	data, err := json.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"supported", "fd_soft", "fd_hard", "fd_kernel_per_process", "fd_system_max", "fd_system_open", "fd_reserve", "recommended_concurrency", "warning"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("missing JSON field %s", key)
		}
	}
	t.Log(string(data))
}
