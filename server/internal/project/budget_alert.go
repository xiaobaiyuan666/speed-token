package project

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/keyquota"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// 项目预算预警（沿用 Key 预算预警 apikey.budget_alerts 的做法）。
//
// 触发：worker 任务 project.budget_alerts 每分钟一次，不放在入账事务里（「用满即拒绝」由网关实时执行，不依赖这里）。
// 只扫「上次扫描以来有变化」的项目：project_budget_scans 记着上次扫描时项目的 project_billed_seq.billed_seq（入账事务里每写入一条
// 记到该项目的有费用用量记录加一，与项目花费同一口径 usage_records.project_id）与项目 version（改预算、改阈值都会加一），
// 两者都没变的项目不查 usage_records。不用「项目里当前 Key 的 quota_used 之和」：Key 移出项目后才入账的记录不会改变它，预警会漏发。
// 规则：按 alert_thresholds_ppm 只发「已越过的最高一档」；站内信 + 邮件（按用户的邮件开关）+ 买家 Webhook project.budget_threshold
// （100% 时 payload.exhausted = true）。去重键带项目、周期起点、预算金额与阈值：同一阈值每周期只发一次，改了预算、到了新周期会重新提醒。

// EventBudgetThreshold 是项目预算预警的 Webhook 事件码（与 webhook.EventProjectBudgetThreshold 相同）。
const EventBudgetThreshold = "project.budget_threshold"

// budgetScanBatch 每轮最多扫多少个项目（变量便于测试调小）。
var budgetScanBatch = 500

func budgetJob(d *app.Deps) app.Job {
	now := time.Now
	if d.Clock != nil {
		now = d.Clock.Now
	}
	return app.Job{Name: "project.budget_alerts", Every: time.Minute, Doc: "项目周期预算到达预警阈值时发站内信、邮件与 Webhook（只扫有新用量的项目）",
		Run: func(ctx context.Context) error { _, err := ScanBudgetAlerts(ctx, d.DB, now()); return err }}
}

type budgetCand struct {
	ID, UserID int64
	Name       string
	Period     int16
	Limit      int64
	Thresholds []int32
	Version    int64
	KeysUsed   int64 // project_billed_seq.billed_seq（字段名沿用）
}

// ScanBudgetAlerts 扫一遍有变化的项目，返回发出的预警条数（去重命中的不算）。单个项目出错只记下、继续扫后面的，
// 出错的项目只推后 scanned_at（project_version 记 -1 保证下一轮重扫），最后把错误汇总返回。
func ScanBudgetAlerts(ctx context.Context, pool *pgxpool.Pool, now time.Time) (int, error) {
	rows, err := pool.Query(ctx, `
		WITH cur AS (
			SELECT p.id, p.user_id, p.name, p.budget_period, p.budget_limit_micros, p.alert_thresholds_ppm, p.version,
			       COALESCE(b.billed_seq, 0)::bigint AS keys_used
			  FROM projects p LEFT JOIN project_billed_seq b ON b.project_id = p.id
			 WHERE p.archived_at IS NULL AND p.budget_period > 0 AND p.budget_limit_micros IS NOT NULL AND cardinality(p.alert_thresholds_ppm) > 0)
		SELECT c.id, c.user_id, c.name, c.budget_period, c.budget_limit_micros, c.alert_thresholds_ppm, c.version, c.keys_used
		  FROM cur c LEFT JOIN project_budget_scans s ON s.project_id = c.id
		 WHERE s.project_id IS NULL OR s.scanned_used <> c.keys_used OR s.project_version <> c.version
		 ORDER BY s.scanned_at NULLS FIRST, c.id LIMIT $1`, budgetScanBatch)
	if err != nil {
		return 0, err
	}
	var cands []budgetCand
	for rows.Next() {
		var c budgetCand
		if err := rows.Scan(&c.ID, &c.UserID, &c.Name, &c.Period, &c.Limit, &c.Thresholds, &c.Version, &c.KeysUsed); err != nil {
			rows.Close()
			return 0, err
		}
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	sent := 0
	var errs []error
	for _, c := range cands {
		var n int
		err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
			var err error
			n, err = budgetCheck(ctx, tx, c, now)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO project_budget_scans (project_id, scanned_used, project_version, scanned_at)
				VALUES ($1, $2, $3, $4) ON CONFLICT (project_id) DO UPDATE
				SET scanned_used = EXCLUDED.scanned_used, project_version = EXCLUDED.project_version, scanned_at = EXCLUDED.scanned_at`,
				c.ID, c.KeysUsed, c.Version, now)
			return err
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("project %s: %w", ids.Format(ids.Project, c.ID), err))
			if _, e := pool.Exec(ctx, `INSERT INTO project_budget_scans (project_id, scanned_used, project_version, scanned_at)
				VALUES ($1, $2, -1, $3) ON CONFLICT (project_id) DO UPDATE SET scanned_at = EXCLUDED.scanned_at`, c.ID, c.KeysUsed, now); e != nil {
				errs = append(errs, e)
			}
			continue
		}
		sent += n
	}
	if len(errs) > 0 {
		return sent, fmt.Errorf("project: %d 个项目的预算预警检查失败：%w", len(errs), errors.Join(errs...))
	}
	return sent, nil
}

// Crossed 返回 used / limit 已越过的最高一档阈值（ppm）；没越过返回 0。
func Crossed(used, limit int64, thresholds []int32) int32 {
	if limit <= 0 || used <= 0 {
		return 0
	}
	var best int32
	for _, t := range thresholds {
		// used / limit >= t / 1e6 ⇔ used × 1e6 >= t × limit（float 防溢出）
		if float64(used)*fullPPM >= float64(t)*float64(limit) && t > best {
			best = t
		}
	}
	return best
}

func pctText(ppm int32) string { return strconv.Itoa(int(ppm/ppmPerPercent)) + "%" }

var periodText = map[int16]string{keyquota.PeriodDay: "每天", keyquota.PeriodWeek: "每周", keyquota.PeriodMonth: "每月"}

// budgetMessage 生成项目预算预警的站内信（含 Webhook 事件数据）。
func budgetMessage(c budgetCand, used int64, t int32, start, end time.Time) notify.Message {
	pid := ids.Format(ids.Project, c.ID)
	reset := end.In(clock.Shanghai).Format("2006-01-02 15:04")
	usage := fmt.Sprintf("本周期（%s，北京时间 %s 起）已用 ¥%s / ¥%s", periodText[c.Period],
		start.In(clock.Shanghai).Format("2006-01-02 15:04"), money.FormatYuan(money.Micros(used), 2), money.FormatYuan(money.Micros(c.Limit), 2))
	m := notify.Message{UserID: c.UserID, Target: "/buy/projects", Event: EventBudgetThreshold,
		DedupeKey: fmt.Sprintf("project_budget:%s:%d:%d:%d", pid, start.Unix(), c.Limit, t),
		EventData: map[string]any{"project_id": pid, "project_name": c.Name, "period": keyquota.PeriodCode(c.Period), "period_start": start,
			"reset_at": end, "threshold_ppm": t, "used_micros": used, "limit_micros": c.Limit, "exhausted": t >= fullPPM, "currency": "CNY"}}
	if t >= fullPPM {
		m.Kind = notify.KindProjectBudgetOut
		m.Title = "项目预算已用尽：" + c.Name
		m.Body = "项目「" + c.Name + "」" + usage + "，本周期内项目下所有 API Key 的后续请求会被拒绝（key_quota_exceeded），" + reset +
			"（北京时间）自动重置。如需继续使用，请在「项目」页调高预算，或把 Key 移出该项目。"
	} else {
		m.Kind = notify.KindProjectBudgetLow
		m.Title = "项目预算已用 " + pctText(t) + "：" + c.Name
		m.Body = "项目「" + c.Name + "」" + usage + "，已达到你设置的 " + pctText(t) + " 预警线；用满后本周期内项目下的请求会被拒绝，" + reset + "（北京时间）重置。"
	}
	return m
}

func budgetCheck(ctx context.Context, q db.Querier, c budgetCand, now time.Time) (int, error) {
	start, end := keyquota.PeriodBounds(c.Period, now)
	used, err := keyquota.ProjectUsedBetween(ctx, q, c.ID, start, now)
	if err != nil {
		return 0, err
	}
	t := Crossed(used, c.Limit, c.Thresholds)
	if t == 0 {
		return 0, nil
	}
	id, err := notify.Send(ctx, q, budgetMessage(c, used, t, start, end))
	if err != nil || id == 0 {
		return 0, err
	}
	return 1, nil
}
