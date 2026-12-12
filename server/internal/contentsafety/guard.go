package contentsafety

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/moderation"
	"speedtoken/server/internal/platform/settings"
)

// 护栏模式与费用看板（CONTRACT 12.5）：
//
//	GET /api/admin/content-safety/guard   当前模式、抽检比例、重点用户天数、单价、是否已配置、今日与本月送检次数和估算费用
//	PUT /api/admin/content-safety/guard   {mode, percent?, watch_days?}：写 system_settings 并写审计 content_safety.guard_mode；
//	                                      不需要两人复核（只有总开关关闭才要）；没配置护栏时只能是 off
//
// 送检次数来自装配层 moderation.WithCallCounter 在 Redis 记的按日计数（只有次数，没有正文）。

// ErrGuardNotConfigured 与 admin.ErrGuardNotConfigured 同一句话（通用系统设置接口与本接口提示一致）。
const ErrGuardNotConfigured = "阿里云 AI 安全护栏未配置，只能保持关闭"

// GuardView 是 GET / PUT 的响应。
type GuardView struct {
	Mode             string  `json:"mode"` // off / sample / always
	Percent          int     `json:"percent"`
	WatchDays        int     `json:"watch_days"`
	PricePer10k      int     `json:"price_per_10k"` // 元 / 万次
	Configured       bool    `json:"configured"`
	TodayCalls       int64   `json:"today_calls"`
	MonthCalls       int64   `json:"month_calls"`
	EstCostToday     float64 `json:"est_cost_today"` // 元，两位小数（按单价估算，以阿里云账单为准）
	EstCostMonth     float64 `json:"est_cost_month"`
	StatsUnavailable bool    `json:"stats_unavailable,omitempty"` // Redis 读不到计数时为 true（次数显示为 0）
}

// GuardBody 是 PUT 的请求。
type GuardBody struct {
	Mode      string `json:"mode"`
	Percent   *int   `json:"percent,omitempty"`    // 0～100
	WatchDays *int   `json:"watch_days,omitempty"` // 0～90（0 = 不设重点用户）
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

func (h *handler) guardView(ctx context.Context) GuardView {
	cs := h.cs(ctx)
	v := GuardView{Mode: cs.GuardMode, Percent: cs.GuardSamplePercent, WatchDays: cs.GuardWatchDays, PricePer10k: cs.GuardPricePer10k,
		Configured: h.d.GuardOK()}
	today, month, err := moderation.GuardCallStats(ctx, h.d.Redis, h.now())
	if err != nil {
		v.StatsUnavailable = true
		if h.d.Log != nil {
			h.d.Log.Warn("contentsafety: 读护栏送检次数失败", "err", err)
		}
	}
	v.TodayCalls, v.MonthCalls = today, month
	v.EstCostToday, v.EstCostMonth = round2(moderation.GuardCostYuan(today, cs.GuardPricePer10k)), round2(moderation.GuardCostYuan(month, cs.GuardPricePer10k))
	return v
}

// GET /api/admin/content-safety/guard
func (h *handler) getGuard(w http.ResponseWriter, r *http.Request) error {
	httpx.OK(w, h.guardView(r.Context()))
	return nil
}

// PUT /api/admin/content-safety/guard
func (h *handler) putGuard(w http.ResponseWriter, r *http.Request) error {
	me, err := staffID(r)
	if err != nil {
		return err
	}
	var b GuardBody
	if err := httpx.ReadJSON(w, r, &b, 4<<10); err != nil {
		return err
	}
	if !slices.Contains([]string{settings.GuardOff, settings.GuardSample, settings.GuardAlways}, b.Mode) {
		return httpx.BadRequest("mode 只能取 off / sample / always")
	}
	if b.Percent != nil && (*b.Percent < 0 || *b.Percent > 100) {
		return httpx.BadRequest("抽检比例取 0～100")
	}
	if b.WatchDays != nil && (*b.WatchDays < 0 || *b.WatchDays > 90) {
		return httpx.BadRequest("重点用户天数取 0～90")
	}
	if b.Mode != settings.GuardOff && !h.d.GuardOK() {
		return httpx.BadRequest(ErrGuardNotConfigured)
	}
	want := map[string]any{settings.ContentSafetyGuardMode: b.Mode}
	if b.Percent != nil {
		want[settings.ContentSafetyGuardSamplePercent] = *b.Percent
	}
	if b.WatchDays != nil {
		want[settings.ContentSafetyGuardWatchDays] = *b.WatchDays
	}
	ctx := r.Context()
	changed := false
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		changed = false
		keys := []string{settings.ContentSafetyGuardMode, settings.ContentSafetyGuardSamplePercent, settings.ContentSafetyGuardWatchDays}
		rows, err := tx.Query(ctx, `SELECT key, value FROM system_settings WHERE key = ANY($1) FOR UPDATE`, keys)
		if err != nil {
			return err
		}
		cur := map[string]json.RawMessage{}
		for rows.Next() {
			var k string
			var v json.RawMessage
			if err := rows.Scan(&k, &v); err != nil {
				rows.Close()
				return err
			}
			cur[k] = v
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		before, after := map[string]any{}, map[string]any{}
		for _, k := range keys {
			nv, ok := want[k]
			if !ok {
				continue
			}
			raw, _ := json.Marshal(nv)
			if old, ok := cur[k]; ok && jsonSame(old, raw) {
				continue
			}
			tag, err := tx.Exec(ctx, `UPDATE system_settings SET value = $2, updated_by = $3, updated_at = now() WHERE key = $1`, k, raw, me)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return httpx.Wrap(httpx.CodeConflict, "系统配置缺失，请联系技术支持", errors.New(k+" 设置项不存在"))
			}
			before[k], after[k] = cur[k], json.RawMessage(raw)
			changed = true
		}
		if !changed {
			return nil
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "content_safety.guard_mode", ObjectType: "system_setting", ObjectID: settings.ContentSafetyGuardMode,
			Before: before, After: after})
	})
	if err != nil {
		return err
	}
	if changed && h.d.Settings != nil {
		h.d.Settings.Invalidate()
	}
	httpx.OK(w, h.guardView(ctx))
	return nil
}

func jsonSame(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return string(a) == string(b)
	}
	xa, _ := json.Marshal(x)
	ya, _ := json.Marshal(y)
	return string(xa) == string(ya)
}
