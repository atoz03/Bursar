package main

import (
	"context"
	"errors"
	"testing"
)

func TestSplitCSVLine(t *testing.T) {
	parts := splitCSVLine("123, NVIDIA A100, 00000000:3B:00.0, 4096")
	if len(parts) != 4 {
		t.Fatalf("len(parts)=%d", len(parts))
	}
	if parts[0] != "123" || parts[3] != "4096" {
		t.Fatalf("unexpected parts=%v", parts)
	}
}

func TestParseGPUDeviceStatusLine(t *testing.T) {
	item, ok := parseGPUDeviceStatusLine("2, GPU-abc, NVIDIA A100-SXM4-80GB, 00000000:3B:00.0, 87, 4096, 81920, 66, 241.5, 400.0")
	if !ok {
		t.Fatal("expected valid GPU status")
	}
	if item.Index != 2 || item.UtilizationPct != 87 || item.MemoryTotalMB != 81920 || item.PowerDrawW != 241.5 {
		t.Fatalf("unexpected item: %+v", item)
	}
}

func TestApplyGPUProcessCounts(t *testing.T) {
	devices := []GPUDeviceStatus{{Index: 0}, {Index: 1}}
	usage := map[int32][]GPUUsage{
		10: {{GPUID: 0}, {GPUID: 0}},
		11: {{GPUID: 0}, {GPUID: 1}},
	}
	got := applyGPUProcessCounts(devices, usage)
	if got[0].ComputeProcesses != 2 || got[1].ComputeProcesses != 1 {
		t.Fatalf("unexpected process counts: %+v", got)
	}
}

func TestParseGPUHealthLine(t *testing.T) {
	idx, fields, ok := parseGPUHealthLine("3, 2, 1, 4, 8, 16")
	if !ok || idx != 3 {
		t.Fatalf("idx=%d ok=%v", idx, ok)
	}
	if fields.ECCUncorrected != 2 || fields.PCIeLinkGen != 1 || fields.PCIeLinkGenMax != 4 || fields.PCIeLinkWidth != 8 || fields.PCIeLinkWidthMax != 16 {
		t.Fatalf("unexpected fields: %+v", fields)
	}
	// 消费级显卡没有 ECC：[N/A] / [Not Supported] 记为 0，其余字段照常解析。
	_, fields, ok = parseGPUHealthLine("0, [N/A], 4, 4, 16, 16")
	if !ok || fields.ECCUncorrected != 0 || fields.PCIeLinkWidth != 16 {
		t.Fatalf("N/A ecc: ok=%v fields=%+v", ok, fields)
	}
	_, fields, ok = parseGPUHealthLine("1, [Not Supported], [N/A], [N/A], [N/A], [N/A]")
	if !ok || fields != (gpuHealthFields{}) {
		t.Fatalf("not supported: ok=%v fields=%+v", ok, fields)
	}
	for _, bad := range []string{"", "x, 0, 1, 1, 1, 1", "0, 1, 2", "Unable to determine the device handle for GPU0000:3B:00.0: Unknown Error"} {
		if _, _, ok := parseGPUHealthLine(bad); ok {
			t.Fatalf("expected %q to be rejected", bad)
		}
	}
}

func TestApplyGPUHealthMergesByIndex(t *testing.T) {
	devices := []GPUDeviceStatus{{Index: 0}, {Index: 1}, {Index: 2}}
	got := applyGPUHealth(devices, map[int32]gpuHealthFields{
		0: {ECCUncorrected: 5, PCIeLinkGen: 4, PCIeLinkGenMax: 4, PCIeLinkWidth: 8, PCIeLinkWidthMax: 16},
		2: {PCIeLinkWidth: 16, PCIeLinkWidthMax: 16},
		7: {ECCUncorrected: 9},
	})
	if got[0].ECCUncorrected != 5 || got[0].PCIeLinkWidth != 8 || got[0].PCIeLinkWidthMax != 16 {
		t.Fatalf("gpu0: %+v", got[0])
	}
	if got[1].ECCUncorrected != 0 || got[1].PCIeLinkWidth != 0 {
		t.Fatalf("gpu1 must stay untouched: %+v", got[1])
	}
	if got[2].PCIeLinkWidth != 16 {
		t.Fatalf("gpu2: %+v", got[2])
	}
	if out := applyGPUHealth(devices, nil); len(out) != 3 {
		t.Fatalf("nil health must be a no-op: %+v", out)
	}
}

func TestParseGPUDeviceStatusLinesSkipsFallenOffGPU(t *testing.T) {
	lines := []string{
		"0, GPU-a, NVIDIA A800 80GB PCIe, 00000000:3B:00.0, 10, 1024, 81920, 40, 80.5, 300.0",
		"Unable to determine the device handle for GPU0000:5E:00.0: Unknown Error",
		"2, GPU-c, NVIDIA A800 80GB PCIe, 00000000:86:00.0, 0, 0, 81920, 35, 60.0, 300.0",
		"2, GPU-c, duplicate, 00000000:86:00.0, 0, 0, 81920, 35, 60.0, 300.0",
	}
	got := parseGPUDeviceStatusLines(lines)
	if len(got) != 2 || got[0].Index != 0 || got[1].Index != 2 || got[1].Name != "NVIDIA A800 80GB PCIe" {
		t.Fatalf("unexpected devices: %+v", got)
	}
}

func TestRunCommandLinesKeepsPartialOutputOnFailure(t *testing.T) {
	lines, err := runCommandLines(context.Background(), "sh", "-c", "echo '0, ok'; echo 'Unable to determine the device handle' ; exit 15")
	if err == nil {
		t.Fatal("non-zero exit must return an error")
	}
	if len(lines) != 2 || lines[0] != "0, ok" {
		t.Fatalf("partial lines lost: %q", lines)
	}
	if _, err := runCommandLines(context.Background(), "definitely-not-a-real-binary-xyz"); !errors.Is(err, errNoNvidiaSMI) {
		t.Fatalf("missing binary must map to errNoNvidiaSMI, got %v", err)
	}
}
