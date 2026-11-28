// Package hostlimits reads the limits of this running server process. It never
// changes process limits, kernel configuration, or the user's shell settings.
package hostlimits

import (
	"fmt"
	"strings"
)

const FDReserve uint64 = 256
const maxJSONInteger uint64 = 1<<53 - 1

// Info values are JSON-safe integers (at most 2^53-1). A zero kernel/system
// value means unavailable; Supported tells whether process limits were read.
// RecommendedConcurrency assumes at least one outbound socket per task and
// retains FDReserve descriptors for the listener, browser/API and runtime.
// It is a descriptor budget, not a performance or upstream-availability promise.
type Info struct {
	Supported              bool   `json:"supported"`
	FDSoft                 uint64 `json:"fd_soft"`
	FDHard                 uint64 `json:"fd_hard"`
	FDKernelPerProcess     uint64 `json:"fd_kernel_per_process"`
	FDSystemMax            uint64 `json:"fd_system_max"`
	FDSystemOpen           uint64 `json:"fd_system_open"`
	FDReserve              uint64 `json:"fd_reserve"`
	RecommendedConcurrency int    `json:"recommended_concurrency"`
	Warning                string `json:"warning"`
}

// Read samples actual process limits, not the ulimit of a separate shell. The
// Go runtime may have raised its own soft limit during process initialization.
func Read() Info {
	soft, hard, ok := processLimits()
	kernel, systemMax, systemOpen := kernelLimits()
	info := Info{Supported: ok, FDSoft: soft, FDHard: hard, FDKernelPerProcess: kernel, FDSystemMax: systemMax, FDSystemOpen: systemOpen, FDReserve: FDReserve}
	var warnings []string
	if !ok {
		warnings = append(warnings, "当前平台无法读取进程文件描述符限制，启动检查不可用")
	}
	for _, value := range []*uint64{&info.FDSoft, &info.FDHard, &info.FDKernelPerProcess, &info.FDSystemMax, &info.FDSystemOpen} {
		if *value > maxJSONInteger {
			*value = maxJSONInteger
			warnings = append(warnings, "无限或超大限制以 JSON 安全上界 9007199254740991 显示")
			break
		}
	}
	// Clamp every value, even when several limits are unlimited.
	info.FDSoft = min(info.FDSoft, maxJSONInteger)
	info.FDHard = min(info.FDHard, maxJSONInteger)
	info.FDKernelPerProcess = min(info.FDKernelPerProcess, maxJSONInteger)
	info.FDSystemMax = min(info.FDSystemMax, maxJSONInteger)
	info.FDSystemOpen = min(info.FDSystemOpen, maxJSONInteger)
	if info.Supported {
		effective := info.effectiveLimit()
		budget := uint64(0)
		if effective > FDReserve {
			budget = effective - FDReserve
		}
		maxInt := uint64(^uint(0) >> 1)
		info.RecommendedConcurrency = int(min(budget, maxInt))
		if effective < 8192 {
			warnings = append(warnings, "进程或内核每进程文件描述符上限偏低；高并发建议评估 ulimit -n 8192，并重启服务；systemd 使用 LimitNOFILE=8192")
		}
	}
	if kernel == 0 {
		warnings = append(warnings, "内核每进程文件描述符上限未知")
	}
	if systemMax == 0 || systemOpen == 0 {
		warnings = append(warnings, "系统级文件描述符总量或用量不可用；不据此推断可用容量")
	}
	info.Warning = strings.Join(warnings, "；")
	return info
}

func (i Info) effectiveLimit() uint64 {
	limit := i.FDSoft
	if i.FDKernelPerProcess > 0 {
		limit = min(limit, i.FDKernelPerProcess)
	}
	return limit
}

// Check refuses only an observed insufficient per-process descriptor budget.
// Unknown OS limits are not invented; callers can display Info.Warning.
func (i Info) Check(concurrency int) error {
	if concurrency < 1 {
		return fmt.Errorf("并发数必须大于 0")
	}
	if !i.Supported {
		return nil
	}
	reserve := i.FDReserve
	if reserve == 0 {
		reserve = FDReserve
	}
	// Avoid overflow even when this method is used with synthetic Info values.
	capacity := i.effectiveLimit()
	requested := uint64(concurrency)
	if capacity < reserve || requested > capacity-reserve {
		return fmt.Errorf("文件描述符预算不足：进程 soft=%d，内核每进程上限=%d（0 表示未知），有效上限=%d；并发 %d 需至少 %d + 预留 %d。请评估 ulimit -n 8192 后重启服务；systemd 服务配置 LimitNOFILE=8192；本程序不会自动提升限制", i.FDSoft, i.FDKernelPerProcess, capacity, concurrency, concurrency, reserve)
	}
	return nil
}

func Check(concurrency int) error { return Read().Check(concurrency) }
