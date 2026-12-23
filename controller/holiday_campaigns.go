package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
)

// 节假日活动（管理端“趣味 → 节假日”）：
//   - 计费折扣：活动期间 GPU 与 CPU 费用同乘 discount_rate。按节点上报时间判定，延迟或重放的上报也按当时的活动计费。
//   - 积分申请自动审批：通用积分申请提交后直接通过，计入会随月初重置的通用积分，记作“临时假期积分”。
//     这条规则只有管理员知道：发给用户的接口、通知与积分记录都不能提到自动审批（见 maskHolidayPointsRequest）。
//   - 页面氛围特效：由前端渲染，后端只保存取值。
//   - 活动结束后向订阅了 holiday.summary 的管理员通道发送一次总结；HA 备机不发送。
//
// 活动在 [start_at, end_at) 内生效，已启用的活动时间不能重叠。总开关 app_settings.holiday_mode_enabled
// 没有写入过时按开启处理，关闭后折扣、自动审批与特效全部停用；已结束的活动仍会发送总结。

const (
	appSettingHolidayModeEnabled = "holiday_mode_enabled"

	// holidayAutoReviewer 是自动审批写入 points_requests.reviewed_by 的审批人。
	holidayAutoReviewer = "system:holiday"
	// holidayAutoApproveNotePrefix 与活动名、编号组成内部审批备注，例如“节假日自动审批：双旦连享 (#3)”。
	holidayAutoApproveNotePrefix = "节假日自动审批："
	// holidayTempPointsMethod 是临时假期积分写入 recharge_records.method 的取值。
	holidayTempPointsMethod = "points_holiday_temp"
	holidayTempPointsName   = "临时假期积分"

	holidayDefaultDiscountRate = 0.5
	holidayNameMaxRunes        = 60
	holidayNoteMaxRunes        = 500
	holidayMaxDuration         = 366 * 24 * time.Hour

	holidaySummaryInterval   = time.Minute
	holidaySummaryJobTimeout = 2 * time.Minute
	holidaySummaryTopUsers   = 5

	holidayStatusActive   = "active"
	holidayStatusUpcoming = "upcoming"
	holidayStatusEnded    = "ended"
	holidayStatusDisabled = "disabled"
)

var errHolidayCampaignSummarized = newWorkspaceError(http.StatusConflict, "holiday_campaign_summarized", "活动总结已发送，时间、折扣与审批规则不能再修改，请新建活动")

// ---------- 数据 ----------

// HolidayCampaign 是一个节假日活动，只用于管理端与内部计算；给用户的内容见 publicHolidayCampaign。
type HolidayCampaign struct {
	ID                        int64      `json:"id"`
	Name                      string     `json:"name"`
	PresetKey                 string     `json:"preset_key"`
	StartAt                   time.Time  `json:"start_at"`
	EndAt                     time.Time  `json:"end_at"`
	Enabled                   bool       `json:"enabled"`
	DiscountEnabled           bool       `json:"discount_enabled"`
	DiscountRate              float64    `json:"discount_rate"`
	AutoApprovePointsRequests bool       `json:"auto_approve_points_requests"`
	AutoApproveMaxAmount      float64    `json:"auto_approve_max_amount"`
	AtmosphereEffect          string     `json:"atmosphere_effect"`
	Note                      string     `json:"note"`
	CreatedBy                 string     `json:"created_by"`
	UpdatedBy                 string     `json:"updated_by"`
	SummarySentAt             *time.Time `json:"summary_sent_at"`
	CreatedAt                 time.Time  `json:"created_at"`
	UpdatedAt                 time.Time  `json:"updated_at"`
}

type holidayCampaignView struct {
	HolidayCampaign
	Status string `json:"status"`
}

// publicHolidayCampaign 是用户能看到的活动内容。自动审批只有管理员知道，不要在这里增加相关字段。
type publicHolidayCampaign struct {
	Name             string    `json:"name"`
	PresetKey        string    `json:"preset_key"`
	StartAt          time.Time `json:"start_at"`
	EndAt            time.Time `json:"end_at"`
	DiscountEnabled  bool      `json:"discount_enabled"`
	DiscountRate     float64   `json:"discount_rate"`
	AtmosphereEffect string    `json:"atmosphere_effect"`
}

// HolidayAuditRequest 是活动期间自动通过的一条积分申请。
type HolidayAuditRequest struct {
	PointsRequest
	RealName string `json:"real_name"`
}

type HolidayAuditUser struct {
	Username       string  `json:"username"`
	RealName       string  `json:"real_name"`
	RequestCount   int     `json:"request_count"`
	ApprovedPoints float64 `json:"approved_points"`
}

// HolidayAuditSummary 汇总活动期间的自动审批与计费。UsageFrom / UsageTo 是实际统计的时段，活动尚未开始时为 null。
type HolidayAuditSummary struct {
	RequestCount   int                `json:"request_count"`
	UniqueUsers    int                `json:"unique_users"`
	ApprovedPoints float64            `json:"approved_points"`
	Users          []HolidayAuditUser `json:"users"`
	UsageFrom      *time.Time         `json:"usage_from"`
	UsageTo        *time.Time         `json:"usage_to"`
	BilledCost     float64            `json:"billed_cost"`
	// EstimatedSaved 按折后费用反推；免费活动没有费用可供反推，为 null。
	EstimatedSaved *float64 `json:"estimated_saved"`
}

// ---------- 存储抽象 ----------

type holidayCampaignBackend interface {
	HolidayModeEnabled(ctx context.Context) (bool, error)
	SetHolidayModeEnabled(ctx context.Context, enabled bool) error
	ListHolidayCampaigns(ctx context.Context) ([]HolidayCampaign, error)
	// ActiveHolidayCampaign 返回 at 时刻生效的活动；没有活动或总开关关闭时返回 nil。
	ActiveHolidayCampaign(ctx context.Context, at time.Time) (*HolidayCampaign, error)
	// SaveHolidayCampaign 在事务锁内读取全部活动并调用 mutate，返回错误时不写入。id 为 0 时新建，
	// 否则修改该活动（不存在时返回 sql.ErrNoRows），因此并发保存不会产生重叠的活动。
	SaveHolidayCampaign(ctx context.Context, id int64, mutate func(cur *HolidayCampaign, all []HolidayCampaign) error) (HolidayCampaign, error)
	DeleteHolidayCampaign(ctx context.Context, id int64) (HolidayCampaign, error)
	ListUnsentHolidaySummaries(ctx context.Context, now time.Time) ([]HolidayCampaign, error)
	// ClaimHolidaySummary 写入 summary_sent_at；已由其他进程写入或活动已被延长时返回 false。
	ClaimHolidaySummary(ctx context.Context, id int64, now time.Time) (bool, error)
	ListHolidayApprovedRequests(ctx context.Context, campaignID int64) ([]HolidayAuditRequest, error)
	SumBilledCost(ctx context.Context, from time.Time, to time.Time) (float64, error)
}

func (s *Server) holidayBackend() holidayCampaignBackend {
	if s.holidayStore != nil {
		return s.holidayStore
	}
	if s.store == nil || s.store.db == nil {
		return nil
	}
	return s.store
}

func (s *Server) holidayNow() time.Time {
	if s.holidayClock != nil {
		return s.holidayClock()
	}
	return time.Now()
}

func (s *Server) emitHolidayEvent(ev AdminNotificationEvent) {
	if s.holidayNotify != nil {
		s.holidayNotify(ev)
		return
	}
	s.notifyAdminsAsync(ev)
}

func (s *Server) activeHolidayCampaign(ctx context.Context, at time.Time) (*HolidayCampaign, error) {
	b := s.holidayBackend()
	if b == nil {
		return nil, nil
	}
	return b.ActiveHolidayCampaign(ctx, at)
}

// ---------- 规则 ----------

func (c HolidayCampaign) covers(t time.Time) bool {
	return !t.Before(c.StartAt) && t.Before(c.EndAt)
}

// statusAt：总开关关闭时，正处于活动时间内的活动按停用显示。
func (c HolidayCampaign) statusAt(now time.Time, modeEnabled bool) string {
	switch {
	case !c.Enabled:
		return holidayStatusDisabled
	case !now.Before(c.EndAt):
		return holidayStatusEnded
	case now.Before(c.StartAt):
		return holidayStatusUpcoming
	case !modeEnabled:
		return holidayStatusDisabled
	}
	return holidayStatusActive
}

func (c HolidayCampaign) discounted() bool {
	return c.DiscountEnabled && c.DiscountRate < 1
}

// costMultiplier 是 GPU 与 CPU 费用共用的倍率；没有活动或活动未开折扣时为 1。
func (c *HolidayCampaign) costMultiplier() float64 {
	if c == nil || !c.discounted() {
		return 1
	}
	return c.DiscountRate
}

// autoApproves 判断活动是否自动通过这条申请。只处理通用积分：节点专属积分不随月初重置清零，不能当作临时积分发放。
func (c *HolidayCampaign) autoApproves(r PointsRequest) bool {
	return c != nil && c.AutoApprovePointsRequests &&
		r.PointsType == pointsRequestTypeGeneral &&
		(c.AutoApproveMaxAmount <= 0 || r.RequestedAmount <= c.AutoApproveMaxAmount)
}

// effectiveWindow 返回活动实际生效过的时段，从未生效时 ok 为 false。停用时间没有单独保存，
// 停用的活动算到最后一次修改为止；建好后一直停用、没有改过的活动视为从未生效。
func (c HolidayCampaign) effectiveWindow() (from time.Time, to time.Time, ok bool) {
	from, to = c.StartAt, c.EndAt
	if !c.Enabled {
		if !c.UpdatedAt.After(c.CreatedAt) {
			return from, from, false
		}
		if c.UpdatedAt.Before(to) {
			to = c.UpdatedAt
		}
	}
	return from, to, to.After(from)
}

// findHolidayOverlap 返回与 candidate 时间重叠的已启用活动；首尾相接不算重叠。
func findHolidayOverlap(candidate HolidayCampaign, all []HolidayCampaign) *HolidayCampaign {
	if !candidate.Enabled {
		return nil
	}
	for i := range all {
		other := &all[i]
		if other.ID == candidate.ID || !other.Enabled {
			continue
		}
		if candidate.StartAt.Before(other.EndAt) && other.StartAt.Before(candidate.EndAt) {
			return other
		}
	}
	return nil
}

// holidayWindowText 例如“2026-12-24 18:00 – 2027-01-03 23:59”。
func holidayWindowText(from time.Time, to time.Time) string {
	const layout = "2006-01-02 15:04"
	return inBeijing(from).Format(layout) + " – " + inBeijing(to).Format(layout)
}

// holidayDiscountText 例如“5 折”；0 为“免费”，1 为“原价”。
func holidayDiscountText(rate float64) string {
	switch {
	case rate <= 0:
		return "免费"
	case rate >= 1:
		return "原价"
	}
	return strconv.FormatFloat(math.Round(rate*1000)/100, 'f', -1, 64) + " 折"
}

// ---------- 校验 ----------

// holidayCampaignReq 的字段都可省略：新建时用默认值，修改时保留原值（列表里的启停开关只提交 enabled）。
type holidayCampaignReq struct {
	Name                      *string  `json:"name"`
	PresetKey                 *string  `json:"preset_key"`
	StartAt                   *string  `json:"start_at"`
	EndAt                     *string  `json:"end_at"`
	Enabled                   *bool    `json:"enabled"`
	DiscountEnabled           *bool    `json:"discount_enabled"`
	DiscountRate              *float64 `json:"discount_rate"`
	AutoApprovePointsRequests *bool    `json:"auto_approve_points_requests"`
	AutoApproveMaxAmount      *float64 `json:"auto_approve_max_amount"`
	AtmosphereEffect          *string  `json:"atmosphere_effect"`
	Note                      *string  `json:"note"`
}

// parseHolidayTime 接受 RFC3339；不带时区的时间按北京时间解释。
func parseHolidayTime(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return inBeijing(t).Truncate(time.Second), nil
	}
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02T15:04:05", "2006-01-02 15:04", "2006-01-02T15:04"} {
		if t, err := time.ParseInLocation(layout, raw, beijingLocation); err == nil {
			return t, nil
		}
	}
	return time.Time{}, workspaceBadRequest("invalid_window", "时间格式不合法，请使用 YYYY-MM-DD HH:MM:SS（北京时间）或 RFC3339")
}

// applyTo 把请求中出现的字段写入活动并校验结果。
func (r holidayCampaignReq) applyTo(c *HolidayCampaign) error {
	if r.Name != nil {
		c.Name = strings.Join(strings.Fields(strings.ReplaceAll(*r.Name, "\x00", "")), " ")
	}
	if r.PresetKey != nil {
		c.PresetKey = strings.TrimSpace(*r.PresetKey)
	}
	if r.StartAt != nil {
		t, err := parseHolidayTime(*r.StartAt)
		if err != nil {
			return err
		}
		c.StartAt = t
	}
	if r.EndAt != nil {
		t, err := parseHolidayTime(*r.EndAt)
		if err != nil {
			return err
		}
		c.EndAt = t
	}
	if r.Enabled != nil {
		c.Enabled = *r.Enabled
	}
	if r.DiscountEnabled != nil {
		c.DiscountEnabled = *r.DiscountEnabled
	}
	if r.DiscountRate != nil {
		c.DiscountRate = *r.DiscountRate
	}
	if r.AutoApprovePointsRequests != nil {
		c.AutoApprovePointsRequests = *r.AutoApprovePointsRequests
	}
	if r.AutoApproveMaxAmount != nil {
		c.AutoApproveMaxAmount = *r.AutoApproveMaxAmount
	}
	if r.AtmosphereEffect != nil {
		c.AtmosphereEffect = strings.TrimSpace(*r.AtmosphereEffect)
	}
	if r.Note != nil {
		c.Note = strings.TrimSpace(strings.ReplaceAll(*r.Note, "\x00", ""))
	}
	return validateHolidayCampaign(c)
}

func validateHolidayCampaign(c *HolidayCampaign) error {
	if c.Name == "" {
		return workspaceBadRequest("invalid_name", "活动名称不能为空")
	}
	if utf8.RuneCountInString(c.Name) > holidayNameMaxRunes {
		return workspaceBadRequest("invalid_name", fmt.Sprintf("活动名称不能超过 %d 个字", holidayNameMaxRunes))
	}
	if c.PresetKey != "" {
		if _, ok := findHolidayPreset(c.PresetKey); !ok {
			return workspaceBadRequest("invalid_preset", "节日预设不存在")
		}
	}
	if c.StartAt.IsZero() || c.EndAt.IsZero() {
		return workspaceBadRequest("invalid_window", "开始时间和结束时间不能为空")
	}
	if !c.EndAt.After(c.StartAt) {
		return workspaceBadRequest("invalid_window", "结束时间必须晚于开始时间")
	}
	if c.EndAt.Sub(c.StartAt) > holidayMaxDuration {
		return workspaceBadRequest("invalid_window", "活动时长不能超过 366 天")
	}
	if !(c.DiscountRate >= 0 && c.DiscountRate <= 1) {
		return workspaceBadRequest("invalid_discount_rate", "折扣倍率需在 0 到 1 之间")
	}
	c.DiscountRate = round4(c.DiscountRate)
	if !(c.AutoApproveMaxAmount >= 0) || math.IsInf(c.AutoApproveMaxAmount, 0) {
		return workspaceBadRequest("invalid_max_amount", "单笔上限不能为负数（0 表示不限）")
	}
	c.AutoApproveMaxAmount = round4(c.AutoApproveMaxAmount)
	if !holidayEffects[c.AtmosphereEffect] {
		return workspaceBadRequest("invalid_effect", "氛围特效不存在")
	}
	if utf8.RuneCountInString(c.Note) > holidayNoteMaxRunes {
		return workspaceBadRequest("invalid_note", fmt.Sprintf("备注不能超过 %d 个字", holidayNoteMaxRunes))
	}
	return nil
}

func holidayRulesChanged(a HolidayCampaign, b HolidayCampaign) bool {
	return !a.StartAt.Equal(b.StartAt) || !a.EndAt.Equal(b.EndAt) ||
		a.DiscountEnabled != b.DiscountEnabled || a.DiscountRate != b.DiscountRate ||
		a.AutoApprovePointsRequests != b.AutoApprovePointsRequests || a.AutoApproveMaxAmount != b.AutoApproveMaxAmount
}

// changeHolidayCampaign 把请求应用到活动上：cur.ID 为 0 表示新建。
func changeHolidayCampaign(cur *HolidayCampaign, all []HolidayCampaign, req holidayCampaignReq, operator string, now time.Time) error {
	prev := *cur
	if prev.ID == 0 {
		cur.Enabled = true
		cur.DiscountEnabled = true
		cur.DiscountRate = holidayDefaultDiscountRate
		cur.AtmosphereEffect = holidayEffectAuto
		cur.CreatedBy = operator
		cur.CreatedAt = now
	}
	if err := req.applyTo(cur); err != nil {
		return err
	}
	// 每个活动只发送一次总结，发送后再改时间或规则会让总结与活动对不上。
	if prev.SummarySentAt != nil && holidayRulesChanged(prev, *cur) {
		return errHolidayCampaignSummarized
	}
	if !cur.EndAt.Equal(prev.EndAt) && !cur.EndAt.After(now) {
		return workspaceBadRequest("invalid_window", "结束时间必须晚于当前时间")
	}
	if other := findHolidayOverlap(*cur, all); other != nil {
		return newWorkspaceError(http.StatusConflict, "holiday_campaign_overlap",
			fmt.Sprintf("时间与已启用的活动「%s」（%s）重叠", other.Name, holidayWindowText(other.StartAt, other.EndAt)))
	}
	cur.UpdatedBy = operator
	cur.UpdatedAt = now
	return nil
}

// ---------- 积分申请自动审批 ----------

func holidayAutoApproveNote(c HolidayCampaign) string {
	return fmt.Sprintf("%s%s (#%d)", holidayAutoApproveNotePrefix, c.Name, c.ID)
}

// holidayTempPointsLabel 把内部审批备注换成用户可见的说法，例如“临时假期积分：双旦连享”。
func holidayTempPointsLabel(reviewNote string) string {
	name, ok := strings.CutPrefix(reviewNote, holidayAutoApproveNotePrefix)
	if !ok {
		return holidayTempPointsName
	}
	if i := strings.LastIndex(name, " (#"); i >= 0 {
		name = name[:i]
	}
	return holidayTempPointsName + "：" + name
}

// maskHolidayPointsRequest 用于发给申请人的积分申请：去掉自动审批的审批人，备注换成用户可见的说法。
func maskHolidayPointsRequest(r PointsRequest) PointsRequest {
	if r.ReviewedBy != holidayAutoReviewer {
		return r
	}
	r.ReviewedBy = ""
	r.ReviewNote = holidayTempPointsLabel(r.ReviewNote)
	return r
}

// autoApproveHolidayPointsRequest 在活动期间直接通过刚提交的积分申请。返回 false 时申请保持待审批，
// 由调用方按原流程通知管理员；查询活动或审批失败同样如此。
func (s *Server) autoApproveHolidayPointsRequest(ctx context.Context, b userWorkspaceBackend, created PointsRequest, now time.Time) (PointsRequest, bool) {
	campaign, err := s.activeHolidayCampaign(ctx, now)
	if err != nil {
		log.Printf("[warn] 查询节假日活动失败，积分申请 #%d 保持待审批：%v", created.RequestID, err)
		return PointsRequest{}, false
	}
	if !campaign.autoApproves(created) {
		return PointsRequest{}, false
	}
	note := holidayAutoApproveNote(*campaign)
	updated, err := b.ReviewPointsRequest(ctx, created.RequestID, now, func(cur *PointsRequest) error {
		return applyPointsRequestApproval(cur, holidayAutoReviewer, created.RequestedAmount, note, now)
	}, s.cfg)
	if err != nil {
		log.Printf("[warn] 节假日自动审批失败，积分申请 #%d 保持待审批：%v", created.RequestID, err)
		return PointsRequest{}, false
	}
	b.RefreshLimitsAfterPointsCredit(ctx, updated.Username)
	amount := updated.RequestedAmount
	if updated.ApprovedAmount != nil {
		amount = *updated.ApprovedAmount
	}
	s.emitHolidayEvent(AdminNotificationEvent{
		EventType:      NotifyEventUserPointsRequestReviewed,
		TargetUsername: updated.Username,
		DedupeKey:      fmt.Sprintf("points_req_review:%d:approved", updated.RequestID),
		Title:          fmt.Sprintf("[积分申请已通过] 到账 %.2f 积分", amount),
		Body: fmt.Sprintf(
			"审批结果：已通过\n到账额度：%.2f\n备注：%s",
			amount, holidayTempPointsLabel(updated.ReviewNote),
		),
		LinkPath: "/user/balance",
		Data: map[string]any{
			"request_id":      updated.RequestID,
			"status":          "approved",
			"approved_amount": amount,
		},
	})
	return updated, true
}

// ---------- 活动总结 ----------

// summarizeHolidayRequests 按账号汇总自动通过的申请，通过额度高的在前。
func summarizeHolidayRequests(requests []HolidayAuditRequest) HolidayAuditSummary {
	out := HolidayAuditSummary{RequestCount: len(requests), Users: []HolidayAuditUser{}}
	index := make(map[string]int)
	for _, r := range requests {
		amount := r.RequestedAmount
		if r.ApprovedAmount != nil {
			amount = *r.ApprovedAmount
		}
		i, ok := index[r.Username]
		if !ok {
			i = len(out.Users)
			index[r.Username] = i
			out.Users = append(out.Users, HolidayAuditUser{Username: r.Username, RealName: r.RealName})
		}
		out.Users[i].RequestCount++
		out.Users[i].ApprovedPoints = round4(out.Users[i].ApprovedPoints + amount)
		out.ApprovedPoints = round4(out.ApprovedPoints + amount)
	}
	out.UniqueUsers = len(out.Users)
	sort.SliceStable(out.Users, func(i, j int) bool {
		a, b := out.Users[i], out.Users[j]
		if a.ApprovedPoints != b.ApprovedPoints {
			return a.ApprovedPoints > b.ApprovedPoints
		}
		return a.Username < b.Username
	})
	return out
}

// estimateHolidaySavings 由折后费用反推优惠额；免费活动没有费用可供反推，返回 nil。
func estimateHolidaySavings(c HolidayCampaign, billed float64) *float64 {
	saved := 0.0
	if c.discounted() {
		if c.DiscountRate <= 0 {
			return nil
		}
		saved = round4(billed/c.DiscountRate - billed)
	}
	return &saved
}

func buildHolidayAudit(ctx context.Context, b holidayCampaignBackend, c HolidayCampaign, now time.Time) (HolidayAuditSummary, []HolidayAuditRequest, error) {
	requests, err := b.ListHolidayApprovedRequests(ctx, c.ID)
	if err != nil {
		return HolidayAuditSummary{}, nil, err
	}
	summary := summarizeHolidayRequests(requests)
	if from, to, ok := c.effectiveWindow(); ok && now.After(from) {
		if now.Before(to) {
			to = now
		}
		if summary.BilledCost, err = b.SumBilledCost(ctx, from, to); err != nil {
			return HolidayAuditSummary{}, nil, err
		}
		from, to = inBeijing(from), inBeijing(to)
		summary.UsageFrom, summary.UsageTo = &from, &to
	}
	summary.EstimatedSaved = estimateHolidaySavings(c, summary.BilledCost)
	return summary, requests, nil
}

func holidaySummaryEvent(c HolidayCampaign, sum HolidayAuditSummary) AdminNotificationEvent {
	lines := []string{"活动时间：" + holidayWindowText(c.StartAt, c.EndAt)}
	if !c.Enabled && sum.UsageTo != nil {
		lines = append(lines, "提前停用："+inBeijing(*sum.UsageTo).Format("2006-01-02 15:04"))
	}
	if c.AutoApprovePointsRequests || sum.RequestCount > 0 {
		lines = append(lines, fmt.Sprintf("自动审批：%d 笔，%d 人，共 %.2f %s", sum.RequestCount, sum.UniqueUsers, sum.ApprovedPoints, holidayTempPointsName))
	} else {
		lines = append(lines, "自动审批：未开启")
	}
	if len(sum.Users) > 0 {
		top := make([]string, 0, holidaySummaryTopUsers)
		for _, u := range sum.Users {
			if len(top) == holidaySummaryTopUsers {
				break
			}
			name := u.Username
			if u.RealName != "" {
				name = fmt.Sprintf("%s（%s）", u.RealName, u.Username)
			}
			top = append(top, fmt.Sprintf("%s %.2f（%d 笔）", name, u.ApprovedPoints, u.RequestCount))
		}
		lines = append(lines, "到账最多："+strings.Join(top, "；"))
	}
	lines = append(lines, fmt.Sprintf("活动期间计费：%.2f 积分", sum.BilledCost))
	switch {
	case !c.discounted():
		lines = append(lines, "折扣：未开启")
	case sum.EstimatedSaved == nil:
		lines = append(lines, "折扣：GPU/CPU 免费，优惠额无法由计费反推")
	default:
		lines = append(lines, fmt.Sprintf("折扣：GPU/CPU %s，约优惠 %.2f 积分", holidayDiscountText(c.DiscountRate), *sum.EstimatedSaved))
	}
	return AdminNotificationEvent{
		EventType: NotifyEventHolidaySummary,
		DedupeKey: fmt.Sprintf("holiday_summary:%d", c.ID),
		Title:     "[节假日活动总结] " + c.Name,
		Body:      strings.Join(lines, "\n"),
		LinkPath:  "/admin/fun?tab=holidays",
		Data: map[string]any{
			"campaign_id":     c.ID,
			"campaign_name":   c.Name,
			"request_count":   sum.RequestCount,
			"unique_users":    sum.UniqueUsers,
			"approved_points": sum.ApprovedPoints,
			"billed_cost":     sum.BilledCost,
			"estimated_saved": sum.EstimatedSaved,
		},
	}
}

// sendDueHolidaySummaries 为已结束且未总结过的活动发送总结，返回本轮发送数。HA 备机直接跳过。
// 统计成功后先写入 summary_sent_at 再发送：重启或多个控制器同时执行时只有一方能写入，不会重复发送；统计失败则下一轮重试。
func (s *Server) sendDueHolidaySummaries(ctx context.Context) (int, error) {
	if s == nil || s.isHAStandbyController() {
		return 0, nil
	}
	b := s.holidayBackend()
	if b == nil {
		return 0, errors.New("database unavailable")
	}
	now := s.holidayNow()
	campaigns, err := b.ListUnsentHolidaySummaries(ctx, now)
	if err != nil {
		return 0, err
	}
	sent := 0
	for _, c := range campaigns {
		if _, _, ran := c.effectiveWindow(); !ran {
			// 未生效过的已结束活动标记为已处理，避免每分钟重复扫库，但不发送总结通知。
			if _, err := b.ClaimHolidaySummary(ctx, c.ID, now); err != nil {
				log.Printf("[warn] 跳过未生效节假日活动标记失败：id=%d err=%v", c.ID, err)
			}
			continue
		}
		summary, _, err := buildHolidayAudit(ctx, b, c, now)
		if err != nil {
			log.Printf("[warn] 节假日活动总结统计失败：id=%d err=%v", c.ID, err)
			continue
		}
		claimed, err := b.ClaimHolidaySummary(ctx, c.ID, now)
		if err != nil {
			log.Printf("[warn] 节假日活动总结状态写入失败：id=%d err=%v", c.ID, err)
			continue
		}
		if !claimed {
			continue
		}
		s.emitHolidayEvent(holidaySummaryEvent(c, summary))
		sent++
	}
	return sent, nil
}

// StartHolidaySummaryWorker 每分钟检查一次已结束的活动。
func (s *Server) StartHolidaySummaryWorker(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(holidaySummaryInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			jobCtx, cancel := context.WithTimeout(ctx, holidaySummaryJobTimeout)
			if n, err := s.sendDueHolidaySummaries(jobCtx); err != nil {
				log.Printf("节假日活动总结检查异常：%v", err)
			} else if n > 0 {
				log.Printf("节假日活动总结：本轮发送 %d 个活动", n)
			}
			cancel()
		}
	}()
}

// ---------- 接口 ----------

// registerHolidayAdminRoutes 挂在 /api/admin 下，仅超级管理员。
func (s *Server) registerHolidayAdminRoutes(admin *gin.RouterGroup) {
	admin.GET("/holidays", s.requireSuperAdmin(), s.handleAdminHolidaysGet)
	admin.PUT("/holidays/settings", s.requireSuperAdmin(), s.handleAdminHolidaySettingsSet)
	admin.POST("/holidays/campaigns", s.requireSuperAdmin(), s.handleAdminHolidayCampaignCreate)
	admin.PUT("/holidays/campaigns/:id", s.requireSuperAdmin(), s.handleAdminHolidayCampaignUpdate)
	admin.DELETE("/holidays/campaigns/:id", s.requireSuperAdmin(), s.handleAdminHolidayCampaignDelete)
	admin.GET("/holidays/campaigns/:id/audit", s.requireSuperAdmin(), s.handleAdminHolidayCampaignAudit)
}

func (s *Server) registerHolidayUserRoutes(user *gin.RouterGroup) {
	user.GET("/holiday-active", s.handleUserHolidayActive)
}

func (s *Server) holidayBackendOr500(c *gin.Context) (holidayCampaignBackend, bool) {
	b := s.holidayBackend()
	if b == nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "存储未初始化"})
		return nil, false
	}
	return b, true
}

// handleAdminHolidaysGet：GET /api/admin/holidays
func (s *Server) handleAdminHolidaysGet(c *gin.Context) {
	b, ok := s.holidayBackendOr500(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	modeEnabled, err := b.HolidayModeEnabled(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	campaigns, err := b.ListHolidayCampaigns(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	now := s.holidayNow()
	views := make([]holidayCampaignView, 0, len(campaigns))
	var active *holidayCampaignView
	for _, campaign := range campaigns {
		view := holidayCampaignView{HolidayCampaign: campaign, Status: campaign.statusAt(now, modeEnabled)}
		if view.Status == holidayStatusActive && active == nil {
			v := view
			active = &v
		}
		views = append(views, view)
	}
	c.JSON(http.StatusOK, gin.H{
		"holiday_mode_enabled": modeEnabled,
		"active_campaign":      active,
		"campaigns":            views,
		"presets":              holidayPresetsAt(now),
	})
}

// handleAdminHolidaySettingsSet：PUT /api/admin/holidays/settings
func (s *Server) handleAdminHolidaySettingsSet(c *gin.Context) {
	b, ok := s.holidayBackendOr500(c)
	if !ok {
		return
	}
	var req struct {
		HolidayModeEnabled *bool `json:"holiday_mode_enabled"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.HolidayModeEnabled == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数不合法"})
		return
	}
	ctx := c.Request.Context()
	prev, err := b.HolidayModeEnabled(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if err := b.SetHolidayModeEnabled(ctx, *req.HolidayModeEnabled); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if e := adminAuditFrom(c); e != nil {
		e.Before = gin.H{"holiday_mode_enabled": prev}
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "holiday_mode_enabled": *req.HolidayModeEnabled})
}

// saveHolidayCampaign 是新建与修改的共同流程，id 为 0 时新建。
func (s *Server) saveHolidayCampaign(c *gin.Context, id int64) {
	b, ok := s.holidayBackendOr500(c)
	if !ok {
		return
	}
	var req holidayCampaignReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数不合法"})
		return
	}
	ctx := c.Request.Context()
	now := s.holidayNow()
	operator := s.currentOperator(c)
	var before HolidayCampaign
	saved, err := b.SaveHolidayCampaign(ctx, id, func(cur *HolidayCampaign, all []HolidayCampaign) error {
		before = *cur
		return changeHolidayCampaign(cur, all, req, operator, now)
	})
	if err != nil {
		writeWorkspaceError(c, err, "活动不存在")
		return
	}
	if e := adminAuditFrom(c); e != nil {
		if id != 0 {
			e.Before = before
		}
		e.After = saved
	}
	modeEnabled, err := b.HolidayModeEnabled(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "campaign": holidayCampaignView{HolidayCampaign: saved, Status: saved.statusAt(now, modeEnabled)}})
}

// handleAdminHolidayCampaignCreate：POST /api/admin/holidays/campaigns
func (s *Server) handleAdminHolidayCampaignCreate(c *gin.Context) {
	s.saveHolidayCampaign(c, 0)
}

// handleAdminHolidayCampaignUpdate：PUT /api/admin/holidays/campaigns/:id，未提交的字段保持不变。
func (s *Server) handleAdminHolidayCampaignUpdate(c *gin.Context) {
	if id, ok := parseWorkspaceID(c, "id"); ok {
		s.saveHolidayCampaign(c, id)
	}
}

// handleAdminHolidayCampaignDelete：DELETE /api/admin/holidays/campaigns/:id
func (s *Server) handleAdminHolidayCampaignDelete(c *gin.Context) {
	b, ok := s.holidayBackendOr500(c)
	if !ok {
		return
	}
	id, ok := parseWorkspaceID(c, "id")
	if !ok {
		return
	}
	deleted, err := b.DeleteHolidayCampaign(c.Request.Context(), id)
	if err != nil {
		writeWorkspaceError(c, err, "活动不存在")
		return
	}
	if e := adminAuditFrom(c); e != nil {
		e.Before = deleted
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// handleAdminHolidayCampaignAudit：GET /api/admin/holidays/campaigns/:id/audit，按当前数据实时统计。
func (s *Server) handleAdminHolidayCampaignAudit(c *gin.Context) {
	b, ok := s.holidayBackendOr500(c)
	if !ok {
		return
	}
	id, ok := parseWorkspaceID(c, "id")
	if !ok {
		return
	}
	ctx := c.Request.Context()
	modeEnabled, err := b.HolidayModeEnabled(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	campaigns, err := b.ListHolidayCampaigns(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	now := s.holidayNow()
	for _, campaign := range campaigns {
		if campaign.ID != id {
			continue
		}
		summary, requests, err := buildHolidayAudit(ctx, b, campaign, now)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"campaign": holidayCampaignView{HolidayCampaign: campaign, Status: campaign.statusAt(now, modeEnabled)},
			"summary":  summary,
			"requests": requests,
		})
		return
	}
	c.JSON(http.StatusNotFound, gin.H{"error": "活动不存在", "reason": "not_found"})
}

// publicHolidayView 返回给用户看的活动内容。没有折扣也没有特效的活动对用户没有可见内容，按没有活动处理，
// 避免出现说不清用途的横幅。
func publicHolidayView(c *HolidayCampaign) *publicHolidayCampaign {
	if c == nil {
		return nil
	}
	effect := resolveHolidayEffect(c.AtmosphereEffect, c.PresetKey)
	if !c.discounted() && effect == holidayEffectNone {
		return nil
	}
	return &publicHolidayCampaign{
		Name:             c.Name,
		PresetKey:        c.PresetKey,
		StartAt:          c.StartAt,
		EndAt:            c.EndAt,
		DiscountEnabled:  c.discounted(),
		DiscountRate:     c.DiscountRate,
		AtmosphereEffect: effect,
	}
}

// handleUserHolidayActive：GET /api/user/holiday-active
func (s *Server) handleUserHolidayActive(c *gin.Context) {
	campaign, err := s.activeHolidayCampaign(c.Request.Context(), s.holidayNow())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	view := publicHolidayView(campaign)
	c.JSON(http.StatusOK, gin.H{"active": view != nil, "campaign": view})
}
