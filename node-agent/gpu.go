package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

var errNoNvidiaSMI = errors.New("未检测到 nvidia-smi")

func (a *NodeAgent) getGPUUsageMap(ctx context.Context) (map[int32][]GPUUsage, error) {
	out := make(map[int32][]GPUUsage)

	lines, err := a.runNvidiaSMI(ctx,
		"--query-compute-apps=pid,gpu_name,gpu_bus_id,used_memory",
		"--format=csv,noheader,nounits",
	)
	if err != nil {
		// 无 GPU/无驱动时允许降级
		if errors.Is(err, errNoNvidiaSMI) {
			return out, nil
		}
		return nil, err
	}

	if len(lines) == 0 {
		// 没有 GPU 进程：不需要总线号到序号的映射，省去一次 nvidia-smi。
		return out, nil
	}
	busIDToIndex, _ := a.getBusIDToIndexMap(ctx)

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := splitCSVLine(line)
		if len(parts) < 4 {
			continue
		}

		pid, err := parseInt32(parts[0])
		if err != nil || pid <= 0 {
			continue
		}

		gpuName := strings.TrimSpace(parts[1])
		busID := strings.TrimSpace(parts[2])
		memMB, _ := strconv.ParseFloat(strings.TrimSpace(parts[3]), 64)

		gpuID := int32(-1)
		if idx, ok := busIDToIndex[normalizeBusID(busID)]; ok {
			gpuID = idx
		}

		out[pid] = append(out[pid], GPUUsage{
			GPUID:    gpuID,
			GPUModel: gpuName,
			GPUBusID: busID,
			MemoryMB: memMB,
		})
	}

	return out, nil
}

func (a *NodeAgent) getGPUDeviceStatuses(ctx context.Context) ([]GPUDeviceStatus, error) {
	lines, err := a.runNvidiaSMIOutput(ctx,
		"--query-gpu=index,uuid,name,pci.bus_id,utilization.gpu,memory.used,memory.total,temperature.gpu,power.draw,power.limit",
		"--format=csv,noheader,nounits",
	)
	if err != nil && errors.Is(err, errNoNvidiaSMI) {
		return []GPUDeviceStatus{}, nil
	}
	out := parseGPUDeviceStatusLines(lines)
	if err != nil {
		// 掉卡时 nvidia-smi 对坏卡报 "Unable to determine the device handle" 并以非零码退出，
		// 其余卡的行仍然完整：按能解析的卡上报，控制器据此得到“实际/应有”卡数。
		if len(out) > 0 {
			return out, nil
		}
		return nil, err
	}
	return out, nil
}

func parseGPUDeviceStatusLines(lines []string) []GPUDeviceStatus {
	out := make([]GPUDeviceStatus, 0, len(lines))
	seen := make(map[int32]struct{}, len(lines))
	for _, line := range lines {
		item, ok := parseGPUDeviceStatusLine(line)
		if !ok {
			continue
		}
		if _, dup := seen[item.Index]; dup {
			continue
		}
		seen[item.Index] = struct{}{}
		out = append(out, item)
	}
	return out
}

// gpuHealthFields 是逐卡硬件健康字段（ECC 未纠正错误、PCIe 链路代数与宽度）。
type gpuHealthFields struct {
	ECCUncorrected   int64
	PCIeLinkGen      int
	PCIeLinkGenMax   int
	PCIeLinkWidth    int
	PCIeLinkWidthMax int
}

const (
	gpuHealthQuery        = "--query-gpu=index,ecc.errors.uncorrected.volatile.total,pcie.link.gen.current,pcie.link.gen.max,pcie.link.width.current,pcie.link.width.max"
	gpuHealthRetryBackoff = 30 * time.Minute
)

// getGPUHealthCached 用独立的 nvidia-smi 查询读取硬件健康字段，与主查询分开：旧驱动不认识某个字段时
// 整条查询失败，只会让健康字段缺省，不影响利用率/显存等实时指标。失败后 30 分钟内不再重试。
func (a *NodeAgent) getGPUHealthCached(ctx context.Context) map[int32]gpuHealthFields {
	now := time.Now()
	a.cacheMu.Lock()
	ttl := a.healthRefreshInterval
	if ttl <= 0 {
		ttl = defaultHealthRefreshInterval
	}
	if now.Before(a.gpuHealthRetryAfter) {
		a.cacheMu.Unlock()
		return nil
	}
	if a.gpuHealthCache != nil && now.Sub(a.gpuHealthCachedAt) < ttl {
		cached := make(map[int32]gpuHealthFields, len(a.gpuHealthCache))
		for k, v := range a.gpuHealthCache {
			cached[k] = v
		}
		a.cacheMu.Unlock()
		return cached
	}
	a.cacheMu.Unlock()

	lines, err := a.runNvidiaSMIOutput(ctx, gpuHealthQuery, "--format=csv,noheader,nounits")
	parsed := make(map[int32]gpuHealthFields, len(lines))
	for _, line := range lines {
		if idx, fields, ok := parseGPUHealthLine(line); ok {
			parsed[idx] = fields
		}
	}
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	if err != nil && len(parsed) == 0 {
		if !errors.Is(err, errNoNvidiaSMI) {
			a.logger.Printf("GPU 硬件健康字段查询失败，%s 后重试（实时指标不受影响）：%v", gpuHealthRetryBackoff, err)
		}
		a.gpuHealthRetryAfter = now.Add(gpuHealthRetryBackoff)
		a.gpuHealthCache = nil
		return nil
	}
	a.gpuHealthCache = parsed
	a.gpuHealthCachedAt = now
	out := make(map[int32]gpuHealthFields, len(parsed))
	for k, v := range parsed {
		out[k] = v
	}
	return out
}

// parseGPUHealthLine 解析 "index, ecc, gen, gen_max, width, width_max"；[N/A]、[Not Supported] 记为 0。
func parseGPUHealthLine(line string) (int32, gpuHealthFields, bool) {
	parts := splitCSVLine(strings.TrimSpace(line))
	if len(parts) < 6 {
		return 0, gpuHealthFields{}, false
	}
	idx, err := parseInt32(parts[0])
	if err != nil || idx < 0 {
		return 0, gpuHealthFields{}, false
	}
	return idx, gpuHealthFields{
		ECCUncorrected:   parseNvidiaInt(parts[1]),
		PCIeLinkGen:      int(parseNvidiaInt(parts[2])),
		PCIeLinkGenMax:   int(parseNvidiaInt(parts[3])),
		PCIeLinkWidth:    int(parseNvidiaInt(parts[4])),
		PCIeLinkWidthMax: int(parseNvidiaInt(parts[5])),
	}, true
}

func parseNvidiaInt(raw string) int64 {
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || v < 0 {
		return 0
	}
	return v
}

// applyGPUHealth 把硬件健康字段合并进逐卡状态；查询不可用时原样返回。
func applyGPUHealth(devices []GPUDeviceStatus, health map[int32]gpuHealthFields) []GPUDeviceStatus {
	if len(devices) == 0 || len(health) == 0 {
		return devices
	}
	for i := range devices {
		h, ok := health[devices[i].Index]
		if !ok {
			continue
		}
		devices[i].ECCUncorrected = h.ECCUncorrected
		devices[i].PCIeLinkGen = h.PCIeLinkGen
		devices[i].PCIeLinkGenMax = h.PCIeLinkGenMax
		devices[i].PCIeLinkWidth = h.PCIeLinkWidth
		devices[i].PCIeLinkWidthMax = h.PCIeLinkWidthMax
	}
	return devices
}

func parseGPUDeviceStatusLine(line string) (GPUDeviceStatus, bool) {
	parts := splitCSVLine(strings.TrimSpace(line))
	if len(parts) < 10 {
		return GPUDeviceStatus{}, false
	}
	idx, err := parseInt32(parts[0])
	if err != nil || idx < 0 {
		return GPUDeviceStatus{}, false
	}
	return GPUDeviceStatus{
		Index:          idx,
		UUID:           strings.TrimSpace(parts[1]),
		Name:           strings.TrimSpace(parts[2]),
		BusID:          strings.TrimSpace(parts[3]),
		UtilizationPct: parseNvidiaFloat(parts[4]),
		MemoryUsedMB:   parseNvidiaFloat(parts[5]),
		MemoryTotalMB:  parseNvidiaFloat(parts[6]),
		TemperatureC:   parseNvidiaFloat(parts[7]),
		PowerDrawW:     parseNvidiaFloat(parts[8]),
		PowerLimitW:    parseNvidiaFloat(parts[9]),
	}, true
}

func parseNvidiaFloat(raw string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || v < 0 {
		return 0
	}
	return v
}

func applyGPUProcessCounts(devices []GPUDeviceStatus, usage map[int32][]GPUUsage) []GPUDeviceStatus {
	if len(devices) == 0 {
		return devices
	}
	byIndex := make(map[int32]int, len(devices))
	for i := range devices {
		byIndex[devices[i].Index] = i
	}
	for _, processGPUs := range usage {
		seen := make(map[int32]struct{}, len(processGPUs))
		for _, item := range processGPUs {
			if _, duplicate := seen[item.GPUID]; duplicate {
				continue
			}
			seen[item.GPUID] = struct{}{}
			if i, ok := byIndex[item.GPUID]; ok {
				devices[i].ComputeProcesses++
			}
		}
	}
	return devices
}

func (a *NodeAgent) getBusIDToIndexMap(ctx context.Context) (map[string]int32, error) {
	now := time.Now()
	a.cacheMu.Lock()
	if len(a.gpuBusMapCache) > 0 && !a.gpuBusMapCachedAt.IsZero() && now.Sub(a.gpuBusMapCachedAt) < a.gpuBusMapCacheTTL {
		cached := make(map[string]int32, len(a.gpuBusMapCache))
		for k, v := range a.gpuBusMapCache {
			cached[k] = v
		}
		a.cacheMu.Unlock()
		return cached, nil
	}
	a.cacheMu.Unlock()

	lines, err := a.runNvidiaSMI(ctx,
		"--query-gpu=index,pci.bus_id",
		"--format=csv,noheader",
	)
	if err != nil {
		if errors.Is(err, errNoNvidiaSMI) {
			return map[string]int32{}, nil
		}
		return nil, err
	}

	out := make(map[string]int32)
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := splitCSVLine(line)
		if len(parts) < 2 {
			continue
		}
		idx64, err := strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 32)
		if err != nil {
			continue
		}
		busID := normalizeBusID(parts[1])
		out[busID] = int32(idx64)
	}
	a.cacheMu.Lock()
	a.gpuBusMapCache = make(map[string]int32, len(out))
	for k, v := range out {
		a.gpuBusMapCache[k] = v
	}
	a.gpuBusMapCachedAt = now
	a.cacheMu.Unlock()
	return out, nil
}

func (a *NodeAgent) getGPUInventory(ctx context.Context) (string, int, error) {
	now := time.Now()
	a.cacheMu.Lock()
	if !a.gpuInventoryCachedAt.IsZero() && now.Sub(a.gpuInventoryCachedAt) < a.gpuInventoryCacheTTL {
		model := a.gpuInventoryModelCache
		count := a.gpuInventoryCountCache
		a.cacheMu.Unlock()
		return model, count, nil
	}
	a.cacheMu.Unlock()

	lines, err := a.runNvidiaSMI(ctx,
		"--query-gpu=name",
		"--format=csv,noheader",
	)
	if err != nil {
		if errors.Is(err, errNoNvidiaSMI) {
			return "", 0, nil
		}
		return "", 0, err
	}
	count := 0
	model := ""
	for _, line := range lines {
		name := strings.TrimSpace(line)
		if name == "" {
			continue
		}
		count++
		if model == "" {
			model = name
		}
	}
	a.cacheMu.Lock()
	a.gpuInventoryModelCache = model
	a.gpuInventoryCountCache = count
	a.gpuInventoryCachedAt = now
	a.cacheMu.Unlock()
	return model, count, nil
}

func (a *NodeAgent) runNvidiaSMI(ctx context.Context, args ...string) ([]string, error) {
	lines, err := a.runNvidiaSMIOutput(ctx, args...)
	if err != nil {
		return nil, err
	}
	return lines, nil
}

// runNvidiaSMIOutput 与 runNvidiaSMI 相同，但 nvidia-smi 以非零码退出时仍返回已输出的行，
// 由调用方决定能否使用部分结果。
func (a *NodeAgent) runNvidiaSMIOutput(ctx context.Context, args ...string) ([]string, error) {
	smiCtx := ctx
	var cancel context.CancelFunc
	if a.gpuCommandTimeout > 0 {
		smiCtx, cancel = context.WithTimeout(ctx, a.gpuCommandTimeout)
		defer cancel()
	}
	return runCommandLines(smiCtx, "nvidia-smi", args...)
}

func runCommandLines(ctx context.Context, name string, args ...string) ([]string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	var lines []string
	if text := strings.TrimSpace(string(b)); text != "" {
		lines = strings.Split(text, "\n")
	}
	if err != nil {
		// Linux 上找不到命令一般是 *exec.Error
		var ee *exec.Error
		if errors.As(err, &ee) {
			return nil, errNoNvidiaSMI
		}
		return lines, fmt.Errorf("%s 执行失败：%w（stderr=%s）", name, err, strings.TrimSpace(stderr.String()))
	}
	return lines, nil
}

func splitCSVLine(line string) []string {
	// nvidia-smi 的 csv 输出本身不包含复杂转义，这里做最小实现即可
	parts := strings.Split(line, ",")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

func parseInt32(s string) (int32, error) {
	v, err := strconv.ParseInt(strings.TrimSpace(s), 10, 32)
	return int32(v), err
}

func normalizeBusID(busID string) string {
	// 统一为大写，去掉多余空格
	return strings.ToUpper(strings.TrimSpace(busID))
}
