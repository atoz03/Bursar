package main

import (
	"reflect"
	"strings"
	"testing"
)

func TestAttributeHighCPULoadExcludesBystanders(t *testing.T) {
	// 64-core node (6400% capacity); alice uses 6150%, bob/carol/dave have tiny or 0% shells.
	procs := []UserProcess{
		{Username: "alice", PID: 101, CPUPercent: 4000, Command: "python train.py"},
		{Username: "alice", PID: 102, CPUPercent: 2150, Command: "python worker.py"},
		{Username: "bob", PID: 201, CPUPercent: 12, Command: "bash"},
		{Username: "carol", PID: 301, CPUPercent: 0, Command: "sshd"},
		{Username: "dave", PID: 401, CPUPercent: 0.5, Command: "vscode-server"},
	}
	attr := attributeHighCPULoad(procs, 64, 6162.5)
	if !reflect.DeepEqual(attr.RelatedUsers, []string{"alice"}) {
		t.Fatalf("expected only [alice], got %v", attr.RelatedUsers)
	}
	if len(attr.TopProcesses) != 2 || attr.TopProcesses[0].PID != 101 || attr.TopProcesses[1].PID != 102 {
		t.Fatalf("expected only alice's high-load processes, got %+v", attr.TopProcesses)
	}
	if !strings.Contains(attr.ReasonSummary, "alice(") || strings.Contains(attr.ReasonSummary, "bob") || strings.Contains(attr.ReasonSummary, "carol") {
		t.Fatalf("unexpected reason summary: %q", attr.ReasonSummary)
	}
	// carol (0% CPU) must not even appear in TopUsers
	for _, u := range attr.TopUsers {
		if u.Username == "carol" {
			t.Fatalf("0%% CPU user carol should be excluded from TopUsers")
		}
	}
}

func TestAttributeHighCPULoadMultipleHeavyUsers(t *testing.T) {
	// 32-core node (3200% capacity): alice 1800%, bob 1300%, idle bystanders < 5%
	procs := []UserProcess{
		{Username: "alice", PID: 10, CPUPercent: 1800, Command: "compile"},
		{Username: "bob", PID: 20, CPUPercent: 1300, Command: "sim"},
		{Username: "eve", PID: 30, CPUPercent: 2, Command: "tmux"},
	}
	attr := attributeHighCPULoad(procs, 32, 3102)
	if !reflect.DeepEqual(attr.RelatedUsers, []string{"alice", "bob"}) {
		t.Fatalf("expected [alice bob], got %v", attr.RelatedUsers)
	}
}

func TestGPUHardwareAlertAttributesOnlyAffectedGPUOwners(t *testing.T) {
	fired := []gpuHardwareCondition{
		{Kind: gpuConditionThermal, GPUIndex: 2, GPUName: "NVIDIA A800", Value: 93},
	}
	procs := []UserProcess{
		{Username: "innocent_on_gpu0", PID: 111, Command: "python a.py", GPUUsage: []GPUUsage{{GPUID: 0, MemoryMB: 40000}}},
		{Username: "innocent_cpu_only", PID: 222, CPUPercent: 10, Command: "bash"},
		{Username: "hot_user", PID: 333, Command: "python burn.py", GPUUsage: []GPUUsage{{GPUID: 2, MemoryMB: 65536}}},
	}
	events := gpuHardwareAlertEventsWithProcesses("60006", fired, 90, procs, governanceTestNow)
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}
	ev := events[0]
	if !strings.Contains(ev.Body, "hot_user(pid=333, 65536MiB)") {
		t.Fatalf("expected hot_user in body, got:\n%s", ev.Body)
	}
	if strings.Contains(ev.Body, "innocent_on_gpu0") || strings.Contains(ev.Body, "innocent_cpu_only") {
		t.Fatalf("unexpected bystander in GPU thermal alert body:\n%s", ev.Body)
	}
	gotUsers, _ := ev.Data["related_usernames"].([]string)
	if !reflect.DeepEqual(gotUsers, []string{"hot_user"}) {
		t.Fatalf("expected related_usernames=[hot_user], got %v", gotUsers)
	}
}
