package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
)

// prefersEnglishNotice 判断用户是否使用英文通知：真实姓名包含拉丁字母且不含汉字时返回 true。
// 平台用户名本身都是 ASCII（如 s2400001、zhang.san），只有真实姓名能区分外籍/国际学生与中文用户。
func prefersEnglishNotice(realName string) bool {
	hasLatin := false
	for _, r := range strings.TrimSpace(realName) {
		if unicode.Is(unicode.Han, r) {
			return false
		}
		if unicode.Is(unicode.Latin, r) {
			hasLatin = true
		}
	}
	return hasLatin
}

func containsHan(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

func userPrefersEnglish(ctx context.Context, q notificationQueryer, username string) bool {
	if q == nil || strings.TrimSpace(username) == "" {
		return false
	}
	var realName string
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(real_name, '') FROM user_accounts WHERE username = $1`, strings.TrimSpace(username)).Scan(&realName); err != nil {
		return false
	}
	return prefersEnglishNotice(realName)
}

func dataString(data map[string]any, key string) string {
	if data == nil {
		return ""
	}
	v, ok := data[key]
	if !ok || v == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

func dataFloat(data map[string]any, key string) (float64, bool) {
	if data == nil {
		return 0, false
	}
	v, ok := data[key]
	if !ok || v == nil {
		return 0, false
	}
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case int32:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	default:
		return 0, false
	}
}

func dataInt(data map[string]any, key string) (int, bool) {
	f, ok := dataFloat(data, key)
	if !ok {
		return 0, false
	}
	return int(math.Round(f)), true
}

// localizeNotificationToEnglish 按事件类型与结构化 data 生成简洁英文标题和正文。
// 数据不足时保留原文本，保证不会输出空白或残缺句子。
func localizeNotificationToEnglish(eventType string, title string, body string, data map[string]any) (string, string) {
	switch eventType {
	case NotifyEventUserPointsBudgetAlert:
		month := dataString(data, "month")
		spent, okSpent := dataFloat(data, "points_spent")
		grant, okGrant := dataFloat(data, "monthly_grant")
		ratio, okRatio := dataFloat(data, "alert_ratio")
		bal, okBal := dataFloat(data, "current_balance")
		if month != "" && okSpent && okGrant && okRatio && okBal {
			pct := strconv.FormatFloat(math.Round(ratio*1000)/10, 'f', -1, 64)
			return fmt.Sprintf("Monthly Budget Alert: %s reached %s%% (%.0f/%.0f pts)", month, pct, spent, grant),
				fmt.Sprintf("Current balance: %.2f pts. You can self-request more points anytime under My Points on the web portal to avoid overdraft.", bal)
		}

	case NotifyEventUserPointsLowBalance:
		bal, okBal := dataFloat(data, "balance")
		thresh, okThresh := dataFloat(data, "threshold")
		if okBal && okThresh {
			return fmt.Sprintf("Low Points Balance: %.2f pts (threshold %.0f)", bal, thresh),
				"Please request more points under My Points on the web portal or check running jobs to avoid overdraft interruption."
		}

	case NotifyEventUserGPUIdleReminder:
		nodeID := dataString(data, "node_id")
		gpus := dataString(data, "gpu_indices")
		mins, okMins := dataInt(data, "idle_minutes")
		pid, okPID := dataInt(data, "pid")
		if nodeID != "" && okMins {
			t := fmt.Sprintf("Idle GPU Reminder: %s GPU %s idle for %d min", nodeID, gpus, mins)
			if gpus == "" {
				t = fmt.Sprintf("Idle GPU Reminder: %s idle for %d min", nodeID, mins)
			}
			if okPID && pid > 0 {
				return t, fmt.Sprintf("PID %d holds GPU memory with near-zero compute. Jobs are not killed automatically; please release memory if done.", pid)
			}
			return t, "GPU memory is held with near-zero compute. Jobs are not killed automatically; please release memory if done."
		}

	case NotifyEventUserGPUAvailable:
		nodeID := dataString(data, "node_id")
		freeCount, okFree := dataInt(data, "free_gpus")
		model := dataString(data, "gpu_model")
		if nodeID != "" && okFree {
			t := fmt.Sprintf("Free GPU Alert: %d GPU(s) free on %s", freeCount, nodeID)
			if model != "" && model != "-" {
				return t, fmt.Sprintf("%d free %s GPU(s) available on %s. This one-time alert has fired; re-subscribe under My Nodes if needed.", freeCount, model, nodeID)
			}
			return t, fmt.Sprintf("%d free GPU(s) available on %s. This one-time alert has fired; re-subscribe under My Nodes if needed.", freeCount, nodeID)
		}

	case NotifyEventUserProcessKilled:
		nodeID := dataString(data, "node_id")
		reason := dataString(data, "reason")
		if containsHan(reason) {
			reason = ""
		}
		if nodeID != "" {
			t := fmt.Sprintf("Process Terminated on %s", nodeID)
			what := "Your processes were terminated" // 清理全部进程时没有 PID 列表，不写数量
			if pidCount, _ := dataInt(data, "pid_count"); pidCount > 0 {
				what = fmt.Sprintf("%d process(es) terminated", pidCount)
			}
			// 维护操作（对齐 UID/GID、解绑）与积分无关，不能引导用户去申请积分。
			if maintenance, _ := data["maintenance"].(bool); maintenance {
				if reason != "" {
					reason = " (" + reason + ")"
				}
				return t, fmt.Sprintf("%s on %s as part of account maintenance%s. This is not related to your points balance.", what, nodeID, reason)
			}
			if reason != "" {
				return t, fmt.Sprintf("%s on %s (%s). Check My Points on the web portal if caused by overdraft.", what, nodeID, reason)
			}
			return t, fmt.Sprintf("%s by the platform on %s. Check My Points on the web portal for details and self-request points if needed.", what, nodeID)
		}

	case NotifyEventUserGPURequestIncoming:
		nodeID := dataString(data, "node_id")
		if nodeID != "" {
			return fmt.Sprintf("GPU Coordination Request on %s", nodeID),
				"Another user sent a GPU request on " + nodeID + ". Please view and reply under My Nodes on the web portal."
		}

	case NotifyEventUserGPURequestResponded:
		nodeID := dataString(data, "node_id")
		action := dataString(data, "action")
		if nodeID != "" {
			verb := "updated"
			if action == "accept" {
				verb = "accepted"
			} else if action == "decline" {
				verb = "declined"
			}
			return fmt.Sprintf("GPU Request %s on %s", verb, nodeID),
				fmt.Sprintf("Your GPU coordination request on %s was %s. Check My Nodes on the web portal for details.", nodeID, verb)
		}

	case NotifyEventUserPointsRequestReviewed:
		status := dataString(data, "status")
		if status == "approved" || strings.Contains(title, "通过") {
			return "Points Request Approved", "Your points request has been approved. Check My Points on the web portal for your updated balance."
		}
		if status == "rejected" || strings.Contains(title, "驳回") {
			return "Points Request Rejected", "Your points request was rejected. Check My Points on the web portal for the reviewer's note."
		}

	case NotifyEventUserAccountRequestReviewed:
		if strings.Contains(title, "通过") || strings.Contains(title, "已开通") || strings.Contains(title, "已处理") {
			return "Node Account Request Approved", "Your node account request has been processed. Check My Accounts on the web portal for details."
		}
		if strings.Contains(title, "驳回") {
			return "Node Account Request Rejected", "Your node account request was rejected. Check My Accounts on the web portal for details."
		}

	case NotifyEventUserProfileChangeReviewed:
		if strings.Contains(title, "通过") {
			return "Profile Change Approved", "Your profile change request has been approved."
		}
		if strings.Contains(title, "驳回") {
			return "Profile Change Rejected", "Your profile change request was rejected. Check your profile on the web portal for details."
		}
	}
	return title, body
}
