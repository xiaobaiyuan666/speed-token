package upstream

import (
	"context"
	"errors"
	"math"
	"math/big"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/pricing"
	"speedtoken/server/internal/pricing/upcost"
)

// 余额与额度（方案 3.7.7，实施细则 3.7、第 0 节第 11 条）：满足任一条件发消息 38，同一档每个北京日最多一次；余额为 0 不暂停。
//   - line：平台 balance_nano 低于卖家设的提醒线 balance_alert_nano；
//   - hours：预计可用时长 < 24 小时。预计可用时长 = 余额 ÷（平台下全部挂牌近 24 小时我方用量 × 各自成本 ÷ 充值汇率）÷ 24，
//     等价于「余额 < 近 24 小时按成本折合的上游消耗」；我方没有用量时不判断（卖家在别处的消耗看不到）；
//   - quota：分组 Key 剩余额度 × 10 < 额度上限。

// ratioPPM = a × 1e6 ÷ b（向下取整，饱和到 int32 上限，listings.upstream_overhead_ppm 是 INT）。
func ratioPPM(a, b int64) int64 {
	if b <= 0 || a <= 0 {
		return 0
	}
	v := new(big.Int).Mul(big.NewInt(a), big.NewInt(upcost.Unit))
	v.Quo(v, big.NewInt(b))
	if !v.IsInt64() || v.Int64() > math.MaxInt32 {
		return math.MaxInt32
	}
	return v.Int64()
}

type platformBal struct {
	id, seller     int64
	name           string
	fx             int64
	balance, alert *int64
}

func balanceAlerts(ctx context.Context, d *app.Deps, now time.Time) error {
	rows, err := d.DB.Query(ctx, `SELECT id, seller_id, name, recharge_fx_ppm, balance_nano, balance_alert_nano FROM supplier_platforms
		WHERE deleted_at IS NULL AND sync_mode <> $1 AND sync_consent_at IS NOT NULL ORDER BY id LIMIT 2000`, enum.SyncOff)
	if err != nil {
		return err
	}
	var ps []platformBal
	for rows.Next() {
		var p platformBal
		if err := rows.Scan(&p.id, &p.seller, &p.name, &p.fx, &p.balance, &p.alert); err != nil {
			rows.Close()
			return err
		}
		ps = append(ps, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	day := beijingDay(now)
	for _, p := range ps {
		spl := ids.Format(ids.SupplierPlatform, p.id)
		target := "/sell/platforms/" + spl
		send := func(title, body, tier string) error {
			_, err := notify.Send(ctx, d.DB, notify.Message{UserID: p.seller, Kind: notify.KindUpstreamBalance, Title: title, Body: body,
				Target: target, DedupeKey: "bal:" + spl + ":" + tier + ":" + day})
			return err
		}
		if p.balance != nil && p.alert != nil && *p.balance < *p.alert {
			if err := send("上游余额不足："+p.name, "上游平台「"+p.name+"」的余额为 "+usdText(*p.balance)+" 美元，低于你设的提醒线 "+usdText(*p.alert)+
				" 美元。余额用完后上游会直接报错，健康检查与路由会绕开相关挂牌，请及时充值。", "line"); err != nil {
				return err
			}
		}
		if p.balance != nil {
			spend, err := platformSpend24(ctx, d, p.id, p.fx, now)
			if err != nil {
				return err
			}
			if spend > 0 && *p.balance < spend {
				if err := send("上游余额预计不足 24 小时："+p.name, "按近 24 小时在本平台的用量与成本估算，上游平台「"+p.name+"」的余额 "+usdText(*p.balance)+
					" 美元预计不足 24 小时用量（只统计经本平台的消耗，不含你在别处的用量），请及时充值。", "hours"); err != nil {
					return err
				}
			}
		}
		qrows, err := d.DB.Query(ctx, `SELECT id, COALESCE(group_name, ''), quota_limit_nano, quota_remaining_nano FROM assets
			WHERE platform_id = $1 AND deleted_at IS NULL AND quota_limit_nano > 0 AND quota_remaining_nano IS NOT NULL
			  AND quota_remaining_nano * 10 < quota_limit_nano`, p.id)
		if err != nil {
			return err
		}
		type q struct {
			aid        int64
			group      string
			limit, rem int64
		}
		var qs []q
		for qrows.Next() {
			var x q
			if err := qrows.Scan(&x.aid, &x.group, &x.limit, &x.rem); err != nil {
				qrows.Close()
				return err
			}
			qs = append(qs, x)
		}
		qrows.Close()
		if err := qrows.Err(); err != nil {
			return err
		}
		for _, x := range qs {
			if err := send("分组 Key 额度不足："+x.group, "分组「"+x.group+"」的 Key 剩余额度 "+usdText(x.rem)+" 美元，低于额度上限 "+usdText(x.limit)+
				" 美元的 10%，用完后上游会拒绝该分组的请求，请在上游调整额度。", "quota:"+ids.Format(ids.Asset, x.aid)); err != nil {
				return err
			}
		}
	}
	return nil
}

// platformSpend24 是平台下全部挂牌近 24 小时我方用量按成本折合的上游消耗（纳美元）：Σ tokens × 成本（微元 / 百万）× 1000 ÷ 充值汇率（ppm）。
// 成本未知的挂牌不计；缓存成本未知（或挂牌不支持缓存）时缓存 token 按输入成本计。
func platformSpend24(ctx context.Context, d *app.Deps, pid, fx int64, now time.Time) (int64, error) {
	if fx <= 0 {
		return 0, nil
	}
	lids, err := queryIDs(ctx, d.DB, `SELECT DISTINCT l.id FROM listings l JOIN assets a ON a.id = l.asset_id
		JOIN usage_hourly h ON h.listing_id = l.id AND h.bucket_start >= $2 WHERE a.platform_id = $1`, pid, now.Add(-24*time.Hour))
	if err != nil {
		return 0, err
	}
	total := new(big.Int)
	for _, lid := range lids {
		u, err := pricing.LoadUpstreamCost(ctx, d.DB, lid, now)
		if errors.Is(err, pricing.ErrNotUpstream) || db.IsNoRows(err) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if !u.Cost.Known() {
			continue
		}
		m, err := mix24(ctx, d.DB, lid, now)
		if err != nil {
			return 0, err
		}
		cr, cw := *u.Cost.In, *u.Cost.In
		if u.CacheSupported && u.Cost.CacheKnown() {
			cr, cw = *u.Cost.CacheRead, *u.Cost.CacheWrite
		}
		for _, t := range [][2]int64{{m.In, *u.Cost.In}, {m.Out, *u.Cost.Out}, {m.CacheRead, cr}, {m.CacheWrite, cw}} {
			if t[0] > 0 {
				total.Add(total, new(big.Int).Mul(big.NewInt(t[0]), big.NewInt(t[1])))
			}
		}
	}
	// tokens × 微元/百万 = 微元 × 1e6；÷ 1e6 得微元；× 1e6 ÷ fx 得微美元；× 1000 得纳美元 → 合计 × 1000 ÷ fx
	total.Mul(total, big.NewInt(1000))
	total.Quo(total, big.NewInt(fx))
	if !total.IsInt64() {
		return math.MaxInt64, nil
	}
	return total.Int64(), nil
}

// usdText 把纳美元写成美元（最多 4 位小数，截断）。
func usdText(n int64) string { return upcost.FormatDecimal(n/100_000, 10_000) }
