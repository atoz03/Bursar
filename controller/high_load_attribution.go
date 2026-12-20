package main

import (
	"fmt"
	"sort"
	"strings"
)

type highCPULoadUser struct {
	Username       string  `json:"username"`
	CPUPercent     float64 `json:"cpu_percent"`
	ShareOfNodePct float64 `json:"share_of_node_percent"`
}

type highCPULoadProcess struct {
	Username   string  `json:"username"`
	PID        int32   `json:"pid"`
	CPUPercent float64 `json:"cpu_percent"`
	Command    string  `json:"command,omitempty"`
}

type highCPULoadAttribution struct {
	RelatedUsers  []string
	TopUsers      []highCPULoadUser
	TopProcesses  []highCPULoadProcess
	ReasonSummary string
	TotalCPUPct   float64
	UsageRatio    float64
	NodeCPUCount  int
}

// attributeHighCPULoad 仅归因真正造成高 CPU 负载的用户与进程，避免把同节点低占用/空转的无关用户记入告警与可疑名单。
func attributeHighCPULoad(procs []UserProcess, nodeCPUCount int, cpuPercentSum float64) highCPULoadAttribution {
	if nodeCPUCount <= 0 {
		nodeCPUCount = 1
	}
	totalCPUPct := float64(nodeCPUCount) * 100.0
	usageRatio := 0.0
	if totalCPUPct > 0 {
		usageRatio = cpuPercentSum / totalCPUPct
	}

	cpuByUser := make(map[string]float64)
	procsByUser := make(map[string][]highCPULoadProcess)
	for _, proc := range procs {
		user := strings.TrimSpace(proc.Username)
		if user == "" || proc.CPUPercent <= 0 {
			continue
		}
		cpuByUser[user] += proc.CPUPercent
		cmd := strings.TrimSpace(proc.Command)
		if len(cmd) > 160 {
			cmd = cmd[:160]
		}
		procsByUser[user] = append(procsByUser[user], highCPULoadProcess{
			Username:   user,
			PID:        proc.PID,
			CPUPercent: round4(proc.CPUPercent),
			Command:    cmd,
		})
	}

	allUsers := make([]highCPULoadUser, 0, len(cpuByUser))
	for user, sum := range cpuByUser {
		if sum <= 0 {
			continue
		}
		share := 0.0
		if totalCPUPct > 0 {
			share = (sum / totalCPUPct) * 100.0
		}
		allUsers = append(allUsers, highCPULoadUser{
			Username:       user,
			CPUPercent:     round4(sum),
			ShareOfNodePct: round4(share),
		})
	}
	sort.Slice(allUsers, func(i, j int) bool {
		if allUsers[i].CPUPercent == allUsers[j].CPUPercent {
			return allUsers[i].Username < allUsers[j].Username
		}
		return allUsers[i].CPUPercent > allUsers[j].CPUPercent
	})

	topN := 10
	if len(allUsers) < topN {
		topN = len(allUsers)
	}
	topUsers := allUsers[:topN]

	// 归因规则：
	// 1. 优先选出真正显著拉高负载的用户：单用户占用至少 1 核（>=100% CPU）且占节点总核数 >=10% 或占当前总负载 >=15%。
	// 2. 若负载非常分散（无单用户达到上述阈值），则取按 CPU 降序累计覆盖 >=50% 负载的头部用户（最多 5 人，且单人需 >=50% CPU）；
	//    若仍为空但存在正 CPU 进程，仅取排名第一的用户。
	relatedSet := make(map[string]struct{})
	relatedUsers := make([]string, 0, 5)
	for _, u := range topUsers {
		shareOfLoad := 0.0
		if cpuPercentSum > 0 {
			shareOfLoad = u.CPUPercent / cpuPercentSum
		}
		shareOfNode := 0.0
		if totalCPUPct > 0 {
			shareOfNode = u.CPUPercent / totalCPUPct
		}
		if u.CPUPercent >= 100.0 && (shareOfNode >= 0.10 || shareOfLoad >= 0.15) {
			relatedSet[u.Username] = struct{}{}
			relatedUsers = append(relatedUsers, u.Username)
		}
	}
	if len(relatedUsers) == 0 && len(topUsers) > 0 {
		covered := 0.0
		for _, u := range topUsers {
			if len(relatedUsers) >= 5 {
				break
			}
			if len(relatedUsers) > 0 && u.CPUPercent < 50.0 {
				break
			}
			relatedSet[u.Username] = struct{}{}
			relatedUsers = append(relatedUsers, u.Username)
			covered += u.CPUPercent
			if cpuPercentSum > 0 && covered/cpuPercentSum >= 0.50 {
				break
			}
		}
	}

	topProcs := make([]highCPULoadProcess, 0, 10)
	for _, u := range relatedUsers {
		topProcs = append(topProcs, procsByUser[u]...)
	}
	sort.Slice(topProcs, func(i, j int) bool {
		if topProcs[i].CPUPercent == topProcs[j].CPUPercent {
			return topProcs[i].PID < topProcs[j].PID
		}
		return topProcs[i].CPUPercent > topProcs[j].CPUPercent
	})
	if len(topProcs) > 10 {
		topProcs = topProcs[:10]
	}

	summaryParts := make([]string, 0, len(relatedUsers))
	for _, u := range topUsers {
		if _, ok := relatedSet[u.Username]; !ok {
			continue
		}
		summaryParts = append(summaryParts, fmt.Sprintf("%s(%.1f%%)", u.Username, u.ShareOfNodePct))
	}

	return highCPULoadAttribution{
		RelatedUsers:  relatedUsers,
		TopUsers:      topUsers,
		TopProcesses:  topProcs,
		ReasonSummary: strings.Join(summaryParts, ", "),
		TotalCPUPct:   totalCPUPct,
		UsageRatio:    usageRatio,
		NodeCPUCount:  nodeCPUCount,
	}
}
