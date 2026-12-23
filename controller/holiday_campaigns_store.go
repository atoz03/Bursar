package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// 节假日活动的存储实现（表结构见迁移 0104）。时间列都是 TIMESTAMPTZ，读出后换算到北京时间。

// advisoryLockHolidayCampaign 与 user_workspace_store.go 的命名空间同一套编号。
const advisoryLockHolidayCampaign = 91004

const holidayCampaignColumns = `id, name, preset_key, start_at, end_at, enabled, discount_enabled, discount_rate,
       auto_approve_points_requests, auto_approve_max_amount, atmosphere_effect, note,
       created_by, updated_by, summary_sent_at, created_at, updated_at`

func scanHolidayCampaign(row interface{ Scan(dest ...any) error }) (HolidayCampaign, error) {
	var c HolidayCampaign
	var summarySentAt sql.NullTime
	if err := row.Scan(
		&c.ID, &c.Name, &c.PresetKey, &c.StartAt, &c.EndAt, &c.Enabled, &c.DiscountEnabled, &c.DiscountRate,
		&c.AutoApprovePointsRequests, &c.AutoApproveMaxAmount, &c.AtmosphereEffect, &c.Note,
		&c.CreatedBy, &c.UpdatedBy, &summarySentAt, &c.CreatedAt, &c.UpdatedAt,
	); err != nil {
		return HolidayCampaign{}, err
	}
	c.StartAt = inBeijing(c.StartAt)
	c.EndAt = inBeijing(c.EndAt)
	c.SummarySentAt = beijingTimePtr(summarySentAt)
	c.CreatedAt = inBeijing(c.CreatedAt)
	c.UpdatedAt = inBeijing(c.UpdatedAt)
	return c, nil
}

func queryHolidayCampaigns(ctx context.Context, q notificationQueryer, where string, args ...any) ([]HolidayCampaign, error) {
	rows, err := q.QueryContext(ctx, `
SELECT `+holidayCampaignColumns+`
FROM holiday_campaigns
`+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]HolidayCampaign, 0)
	for rows.Next() {
		c, err := scanHolidayCampaign(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func queryHolidayModeEnabled(ctx context.Context, q notificationQueryer) (bool, error) {
	var value string
	err := q.QueryRowContext(ctx, `SELECT value FROM app_settings WHERE key=$1`, appSettingHolidayModeEnabled).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return parseSettingBool(value, true), nil
}

// queryActiveHolidayCampaign 供计费事务与普通查询共用。没有覆盖 at 的活动时不再查总开关。
func queryActiveHolidayCampaign(ctx context.Context, q notificationQueryer, at time.Time) (*HolidayCampaign, error) {
	campaigns, err := queryHolidayCampaigns(ctx, q, `
WHERE enabled AND start_at <= $1 AND end_at > $1
ORDER BY start_at DESC, id DESC
LIMIT 1`, at)
	if err != nil || len(campaigns) == 0 {
		return nil, err
	}
	modeEnabled, err := queryHolidayModeEnabled(ctx, q)
	if err != nil || !modeEnabled {
		return nil, err
	}
	return &campaigns[0], nil
}

func (s *Store) HolidayModeEnabled(ctx context.Context) (bool, error) {
	return queryHolidayModeEnabled(ctx, s.db)
}

func (s *Store) SetHolidayModeEnabled(ctx context.Context, enabled bool) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO app_settings(key, value, updated_at)
VALUES($1,$2,NOW())
ON CONFLICT (key) DO UPDATE
SET value=EXCLUDED.value, updated_at=NOW()`, appSettingHolidayModeEnabled, strconv.FormatBool(enabled))
	return err
}

func (s *Store) ListHolidayCampaigns(ctx context.Context) ([]HolidayCampaign, error) {
	return queryHolidayCampaigns(ctx, s.db, `ORDER BY start_at DESC, id DESC`)
}

func (s *Store) ActiveHolidayCampaign(ctx context.Context, at time.Time) (*HolidayCampaign, error) {
	return queryActiveHolidayCampaign(ctx, s.db, at)
}

func (s *Store) SaveHolidayCampaign(ctx context.Context, id int64, mutate func(cur *HolidayCampaign, all []HolidayCampaign) error) (HolidayCampaign, error) {
	var out HolidayCampaign
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		if err := lockWorkspaceKeyTx(ctx, tx, advisoryLockHolidayCampaign, "campaigns"); err != nil {
			return err
		}
		all, err := queryHolidayCampaigns(ctx, tx, `ORDER BY id FOR UPDATE`)
		if err != nil {
			return err
		}
		var cur HolidayCampaign
		if id != 0 {
			for _, c := range all {
				if c.ID == id {
					cur = c
				}
			}
			if cur.ID == 0 {
				return sql.ErrNoRows
			}
		}
		if err := mutate(&cur, all); err != nil {
			return err
		}
		args := []any{
			cur.Name, cur.PresetKey, cur.StartAt, cur.EndAt, cur.Enabled, cur.DiscountEnabled, cur.DiscountRate,
			cur.AutoApprovePointsRequests, cur.AutoApproveMaxAmount, cur.AtmosphereEffect, cur.Note,
			cur.UpdatedBy, cur.UpdatedAt,
		}
		if id == 0 {
			out, err = scanHolidayCampaign(tx.QueryRowContext(ctx, `
INSERT INTO holiday_campaigns(
  name, preset_key, start_at, end_at, enabled, discount_enabled, discount_rate,
  auto_approve_points_requests, auto_approve_max_amount, atmosphere_effect, note,
  updated_by, updated_at, created_by, created_at
)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
RETURNING `+holidayCampaignColumns, append(args, cur.CreatedBy, cur.CreatedAt)...))
			return err
		}
		out, err = scanHolidayCampaign(tx.QueryRowContext(ctx, `
UPDATE holiday_campaigns
SET name=$1, preset_key=$2, start_at=$3, end_at=$4, enabled=$5, discount_enabled=$6, discount_rate=$7,
    auto_approve_points_requests=$8, auto_approve_max_amount=$9, atmosphere_effect=$10, note=$11,
    updated_by=$12, updated_at=$13
WHERE id=$14
RETURNING `+holidayCampaignColumns, append(args, id)...))
		return err
	})
	if err != nil {
		return HolidayCampaign{}, err
	}
	return out, nil
}

func (s *Store) DeleteHolidayCampaign(ctx context.Context, id int64) (HolidayCampaign, error) {
	return scanHolidayCampaign(s.db.QueryRowContext(ctx, `
DELETE FROM holiday_campaigns
WHERE id=$1
RETURNING `+holidayCampaignColumns, id))
}

func (s *Store) ListUnsentHolidaySummaries(ctx context.Context, now time.Time) ([]HolidayCampaign, error) {
	return queryHolidayCampaigns(ctx, s.db, `
WHERE summary_sent_at IS NULL AND end_at <= $1
ORDER BY end_at, id`, now)
}

func (s *Store) ClaimHolidaySummary(ctx context.Context, id int64, now time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
UPDATE holiday_campaigns
SET summary_sent_at=$2
WHERE id=$1 AND summary_sent_at IS NULL AND end_at <= $2`, id, now)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ListHolidayApprovedRequests 按内部审批备注末尾的活动编号查找，活动改过时间也不会漏计或串到别的活动。
func (s *Store) ListHolidayApprovedRequests(ctx context.Context, campaignID int64) ([]HolidayAuditRequest, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT pr.request_id, pr.username, pr.points_type, pr.node_id, pr.requested_amount, pr.approved_amount,
       pr.category, pr.reason, pr.status, pr.reviewed_by, pr.review_note, pr.reviewed_at, pr.created_at,
       COALESCE(NULLIF(TRIM(ua.real_name), ''), NULLIF(TRIM(ap.real_name), ''), '') AS real_name
FROM points_requests pr
LEFT JOIN user_accounts ua ON ua.username = pr.username
LEFT JOIN admin_profiles ap ON ap.username = pr.username
WHERE pr.status='approved' AND pr.reviewed_by=$1 AND pr.review_note LIKE $2
ORDER BY pr.created_at DESC, pr.request_id DESC`, holidayAutoReviewer, fmt.Sprintf("%% (#%d)", campaignID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]HolidayAuditRequest, 0)
	for rows.Next() {
		var item HolidayAuditRequest
		var approved sql.NullFloat64
		var reviewedAt sql.NullTime
		if err := rows.Scan(append(scanPointsRequestInto(&item.PointsRequest, &approved, &reviewedAt), &item.RealName)...); err != nil {
			return nil, err
		}
		finishPointsRequestScan(&item.PointsRequest, approved, reviewedAt)
		out = append(out, item)
	}
	return out, rows.Err()
}

// SumBilledCost 返回 [from, to) 内用量记录的计费合计，已按保留期删除的记录不计入。
func (s *Store) SumBilledCost(ctx context.Context, from time.Time, to time.Time) (float64, error) {
	var total float64
	// usage_records.timestamp 是北京时间墙上时间（TIMESTAMP），按墙上时间比较。
	err := s.db.QueryRowContext(ctx, `
SELECT COALESCE(SUM(cost), 0)::DOUBLE PRECISION
FROM usage_records
WHERE timestamp >= $1 AND timestamp < $2`, inBeijing(from), inBeijing(to)).Scan(&total)
	return round4(total), err
}
