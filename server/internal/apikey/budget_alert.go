package apikey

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
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// Key 预算预警。
//
// 触发方式：worker 任务 apikey.budget_alerts 每分钟一次（不放在入账事务里：周期用量要按 usage_records 汇总，
// 放进每笔入账会拖慢入账；预警晚一分钟可以接受，「用满即拒绝」由网关实时执行，不依赖这里）。
// 只扫「上次扫描以来有变化」的 Key：key_budget_scans 记着上次扫描时的 quota_used（每笔入账都会累加，等于这把 Key 的用量计数器）
// 与 version（改额度、改阈值都会加一），两者都没变的 Key 不查 usage_records。
//
// 规则：周期额度（quota_period + period_limit_micros）与总额度（quota_limit）各自按 alert_thresholds_ppm 判断，
// 只发「已越过的最高一档」（一次从 0 跳到 100% 不会连发 80% 和 100% 两条）。
// 站内信 + 邮件（按用户的邮件开关）+ 买家 Webhook（key.quota_threshold / key.quota_exhausted，经 notify.EventHook）。
// 去重键带额度值与周期起点：同一阈值每周期只发一次；改了额度、到了新周期会重新提醒。
// 总额度用满（100%）与入账时的「Key 额度已用尽」（quota_notify.go）共用去重键，两边谁先到谁发，只发一条。

// budgetScanBatch 每轮最多扫多少把 Key（变量便于测试调小）。
var budgetScanBatch = 500

func budgetJob(d *app.Deps) app.Job {
	now := time.Now
	if d.Clock != nil {
		now = d.Clock.Now
	}
	return app.Job{Name: "apikey.budget_alerts", Every: time.Minute, Doc: "Key 周期额度 / 总额度到达预警阈值时发站内信、邮件与 Webhook（只扫有新用量的 Key）",
		Run: func(ctx context.Context) error { _, err := ScanBudgetAlerts(ctx, d.DB, now()); return err }}
}

type budgetCand struct {
	ID, UserID         int64
	Name, Prefix, Tail string
	QuotaLimit         *int64
	QuotaUsed          int64
	Period             int16
	PeriodLimit        *int64
	Thresholds         []int32
	Version            int64
}

// budgetCheckFn 便于测试注入单把 Key 的失败。
var budgetCheckFn = budgetCheck

// ScanBudgetAlerts 扫一遍有变化的 Key，返回发出的预警条数（去重命中的不算）。
//
//   - 按上次扫描时间排序（从没扫过的在前），每批 500 把：有变化的 Key 超过 500 把时轮流扫到，不会只扫 ID 最小的那批、其余永远收不到预警。
//   - 单把 Key 出错（发通知、入队 Webhook 失败等）只记下错误、继续扫后面的 Key；出错的 Key 只把 scanned_at 推到本次，
//     水位（scanned_used / key_version）不动，下一轮排到后面再试，不会一直占在队首挡住别的 Key。
//     全部扫完后把出错汇总成一个 error 返回（由任务框架记日志）。
func ScanBudgetAlerts(ctx context.Context, pool *pgxpool.Pool, now time.Time) (int, error) {
	rows, err := pool.Query(ctx, `
		SELECT k.id, k.user_id, k.name, k.key_prefix, k.key_tail, k.quota_limit, k.quota_used, k.quota_period, k.period_limit_micros,
		       k.alert_thresholds_ppm, k.version
		  FROM api_keys k LEFT JOIN key_budget_scans s ON s.api_key_id = k.id
		 WHERE k.status <> $1 AND cardinality(k.alert_thresholds_ppm) > 0
		   AND (k.quota_limit > 0 OR (k.quota_period > 0 AND k.period_limit_micros IS NOT NULL))
		   AND (s.api_key_id IS NULL OR s.scanned_used <> k.quota_used OR s.key_version <> k.version)
		 ORDER BY s.scanned_at NULLS FIRST, k.id LIMIT $2`, enum.KeyDeleted, budgetScanBatch)
	if err != nil {
		return 0, err
	}
	var cands []budgetCand
	for rows.Next() {
		var c budgetCand
		if err := rows.Scan(&c.ID, &c.UserID, &c.Name, &c.Prefix, &c.Tail, &c.QuotaLimit, &c.QuotaUsed, &c.Period, &c.PeriodLimit,
			&c.Thresholds, &c.Version); err != nil {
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
			n, err = budgetCheckFn(ctx, tx, c, now)
			if err != nil {
				return err
			}
			var start any
			if c.Period != keyquota.PeriodNone {
				st, _ := keyquota.PeriodBounds(c.Period, now)
				start = st
			}
			_, err = tx.Exec(ctx, `INSERT INTO key_budget_scans (api_key_id, scanned_used, key_version, period_start, scanned_at)
				VALUES ($1, $2, $3, $4, $5) ON CONFLICT (api_key_id) DO UPDATE
				SET scanned_used = EXCLUDED.scanned_used, key_version = EXCLUDED.key_version, period_start = EXCLUDED.period_start, scanned_at = EXCLUDED.scanned_at`,
				c.ID, c.QuotaUsed, c.Version, start, now)
			return err
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("key %s: %w", ids.Format(ids.APIKey, c.ID), err))
			// 只推后扫描时间；新建的水位行 key_version 记 -1（与真实版本号必不相等），保证下一轮仍会重扫
			if _, e := pool.Exec(ctx, `INSERT INTO key_budget_scans (api_key_id, scanned_used, key_version, scanned_at)
				VALUES ($1, $2, -1, $3) ON CONFLICT (api_key_id) DO UPDATE SET scanned_at = EXCLUDED.scanned_at`, c.ID, c.QuotaUsed, now); e != nil {
				errs = append(errs, e)
			}
			continue
		}
		sent += n
	}
	if len(errs) > 0 {
		return sent, fmt.Errorf("apikey: %d 把 Key 的预算预警检查失败：%w", len(errs), errors.Join(errs...))
	}
	return sent, nil
}

// crossed 返回 used / limit 已越过的最高一档阈值（ppm）；没越过返回 0。
func crossed(used, limit int64, thresholds []int32) int32 {
	if limit <= 0 || used <= 0 {
		return 0
	}
	var best int32
	for _, t := range thresholds {
		// used / limit >= t / 1e6  ⇔  used × 1e6 >= t × limit（用 float 防溢出：额度上限 1e15 微元 × 1e6 会超 int64）
		if float64(used)*fullPPM >= float64(t)*float64(limit) && t > best {
			best = t
		}
	}
	return best
}

func pctText(ppm int32) string { return strconv.Itoa(int(ppm/ppmPerPercent)) + "%" }

var periodLabel = map[int16]string{keyquota.PeriodDay: "每天", keyquota.PeriodWeek: "每周", keyquota.PeriodMonth: "每月"}

func budgetCheck(ctx context.Context, q db.Querier, c budgetCand, now time.Time) (int, error) {
	sent := 0
	kid := ids.Format(ids.APIKey, c.ID)
	base := map[string]any{"key_id": kid, "key_name": c.Name, "key_masked": Mask(c.Prefix, c.Tail), "currency": "CNY"}
	data := func(extra map[string]any) map[string]any {
		m := make(map[string]any, len(base)+len(extra))
		for k, v := range base {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	// 周期额度
	if c.Period != keyquota.PeriodNone && c.PeriodLimit != nil {
		st, end := keyquota.PeriodBounds(c.Period, now)
		used, err := keyquota.UsedBetween(ctx, q, c.ID, st, now)
		if err != nil {
			return sent, err
		}
		if t := crossed(used, *c.PeriodLimit, c.Thresholds); t > 0 {
			limit := *c.PeriodLimit
			reset := end.In(clock.Shanghai).Format("2006-01-02 15:04")
			ev := map[string]any{"scope": "period", "period": keyquota.PeriodCode(c.Period), "period_start": st, "reset_at": end,
				"threshold_ppm": t, "used_micros": used, "limit_micros": limit}
			m := notify.Message{UserID: c.UserID, Target: "/buy/keys",
				DedupeKey: fmt.Sprintf("period:%s:%d:%d:%d", kid, st.Unix(), limit, t), EventData: data(ev)}
			usage := fmt.Sprintf("本周期（%s，北京时间 %s 起）已用 ¥%s / ¥%s", periodLabel[c.Period],
				st.In(clock.Shanghai).Format("2006-01-02 15:04"), money.FormatYuan(money.Micros(used), 2), money.FormatYuan(money.Micros(limit), 2))
			if t >= fullPPM {
				m.Kind, m.Event = notify.KindKeyPeriodOut, "key.quota_exhausted"
				m.Title = "API Key 周期额度已用尽：" + c.Name
				m.Body = "API Key「" + c.Name + "」" + usage + "，本周期内后续请求会被拒绝，" + reset + "（北京时间）自动重置。如需继续使用，请调整周期额度或更换 Key。"
			} else {
				m.Kind, m.Event = notify.KindKeyPeriodLow, "key.quota_threshold"
				m.Title = "API Key 周期额度已用 " + pctText(t) + "：" + c.Name
				m.Body = "API Key「" + c.Name + "」" + usage + "，已达到你设置的 " + pctText(t) + " 预警线；用满后本周期内请求会被拒绝，" + reset + "（北京时间）重置。"
			}
			id, err := notify.Send(ctx, q, m)
			if err != nil {
				return sent, err
			}
			if id != 0 {
				sent++
			}
		}
	}
	// 总额度
	if c.QuotaLimit != nil && *c.QuotaLimit > 0 {
		limit := *c.QuotaLimit
		if t := crossed(c.QuotaUsed, limit, c.Thresholds); t > 0 {
			ev := map[string]any{"scope": "lifetime", "threshold_ppm": t, "used_micros": c.QuotaUsed, "limit_micros": limit}
			var m notify.Message
			if t >= fullPPM {
				m = quotaOutMessage(c.ID, c.UserID, c.Name, limit)
				m.EventData = data(ev)
			} else {
				m = notify.Message{UserID: c.UserID, Kind: notify.KindKeyQuotaLow, Target: "/buy/keys", Event: "key.quota_threshold",
					Title: "API Key 额度已用 " + pctText(t) + "：" + c.Name,
					Body: "API Key「" + c.Name + "」已用 ¥" + money.FormatYuan(money.Micros(c.QuotaUsed), 2) + " / ¥" + money.FormatYuan(money.Micros(limit), 2) +
						"，已达到你设置的 " + pctText(t) + " 预警线，用尽后请求将被拒绝。",
					DedupeKey: fmt.Sprintf("quota_low:%s:%d:%d", kid, limit, t), EventData: data(ev)}
			}
			id, err := notify.Send(ctx, q, m)
			if err != nil {
				return sent, err
			}
			if id != 0 {
				sent++
			}
		}
	}
	return sent, nil
}
